package workbench

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"
	"github.com/openai/openai-go/v3/shared"
)

type wireObject = map[string]any

type gatewayError struct{ status int }

func (gatewayError) Error() string { return ErrUnavailable.Error() }

func (gatewayError) Unwrap() error { return ErrUnavailable }

func gatewayFailure(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var api *openai.Error
	if errors.As(err, &api) {
		return gatewayError{status: api.StatusCode}
	}
	return ErrUnavailable
}

type streamedCall struct {
	id, name, itemID string
	input            bytes.Buffer
	started          bool
}

type modelStream struct {
	tools  map[string]bool
	calls  map[int64]*streamedCall
	emit   func(Event) error
	bytes  int
	tokens int64
	reason string
}

func (s *Service) stream(ctx context.Context, user, model, system string, messages []modelMessage, tools []Tool, emit func(Event) error) error {
	if !s.Configured() {
		return ErrUnavailable
	}
	turn := &modelStream{tools: knownTools(tools), calls: make(map[int64]*streamedCall), emit: emit}
	var err error
	if s.config.APIMode == "responses" {
		err = s.streamResponses(ctx, user, model, system, messages, tools, turn)
	} else {
		err = s.streamChat(ctx, model, system, messages, tools, turn)
	}
	if turn.tokens == 0 && (turn.bytes > 0 || len(turn.calls) > 0) {
		turn.tokens = estimateTurnTokens(system, messages, turn.bytes)
	}
	s.record(ctx, user, turn.tokens)
	if err != nil {
		return err
	}
	if turn.reason == "" {
		return errBadStream
	}
	return turn.finish()
}

func estimateTurnTokens(system string, messages []modelMessage, outputBytes int) int64 {
	total := int64(estimateTokens(system)) + int64(outputBytes+3)/4
	for _, msg := range messages {
		for _, part := range msg.parts {
			switch part.kind {
			case "image", "file":
				total += 1500
			default:
				total += int64(estimateTokens(part.content))
			}
		}
		for _, call := range msg.calls {
			total += int64(estimateTokens(call.name)) + int64(estimateTokens(string(call.input)))
		}
	}
	return max(1, total)
}

func (s *Service) streamChat(ctx context.Context, model, system string, messages []modelMessage, tools []Tool, turn *modelStream) error {
	params := openai.ChatCompletionNewParams{
		Model:         shared.ChatModel(model),
		StreamOptions: openai.ChatCompletionStreamOptionsParam{IncludeUsage: openai.Bool(true)},
	}
	options := []option.RequestOption{option.WithJSONSet("messages", chatMessages(system, messages))}
	if len(tools) != 0 {
		options = append(options, option.WithJSONSet("tools", wireTools(tools, false)))
	}
	stream := s.gateway.chat.NewStreaming(ctx, params, options...)
	defer stream.Close()
	for stream.Next() {
		chunk := stream.Current()
		turn.tokens = max(turn.tokens, chunk.Usage.TotalTokens)
		for _, choice := range chunk.Choices {
			if choice.Index != 0 {
				continue
			}
			if choice.FinishReason != "" {
				turn.reason = normalizeFinish(string(choice.FinishReason))
			}
			delta := choice.Delta
			if err := turn.text("text-delta", delta.Content+delta.Refusal, ""); err != nil {
				return err
			}
			if err := turn.text("reasoning-delta", chatReasoning(delta.RawJSON()), ""); err != nil {
				return err
			}
			for _, call := range delta.ToolCalls {
				if err := turn.call(call.Index, call.ID, call.Function.Name, "", call.Function.Arguments); err != nil {
					return err
				}
			}
		}
	}
	if err := stream.Err(); err != nil {
		return gatewayFailure(ctx, err)
	}
	return nil
}

func chatReasoning(raw string) string {
	if !strings.Contains(raw, "reasoning") {
		return ""
	}
	var extra struct {
		Content string `json:"reasoning_content"`
		Text    string `json:"reasoning"`
	}
	_ = json.Unmarshal([]byte(raw), &extra)
	if extra.Content != "" {
		return extra.Content
	}
	return extra.Text
}

func (s *Service) streamResponses(ctx context.Context, user, model, system string, messages []modelMessage, tools []Tool, turn *modelStream) error {
	params := responses.ResponseNewParams{Model: shared.ResponsesModel(model), Instructions: openai.String(system)}
	options := []option.RequestOption{option.WithJSONSet("input", s.responseMessages(user, messages))}
	if len(tools) != 0 {
		options = append(options, option.WithJSONSet("tools", wireTools(tools, true)))
	}
	stream := s.gateway.responses.NewStreaming(ctx, params, options...)
	defer stream.Close()
	for stream.Next() {
		chunk := stream.Current()
		var err error
		switch chunk.Type {
		case "response.output_text.delta", "response.refusal.delta":
			err = turn.text("text-delta", chunk.Delta, chunk.ItemID)
		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			err = turn.text("reasoning-delta", chunk.Delta, chunk.ItemID)
		case "response.output_item.added":
			switch chunk.Item.Type {
			case "function_call":
				err = turn.call(chunk.OutputIndex, chunk.Item.CallID, chunk.Item.Name, chunk.Item.ID, "")
			case "reasoning":
				err = turn.emit(Event{Type: "reasoning-start", itemID: chunk.Item.ID})
			}
		case "response.function_call_arguments.delta":
			err = turn.call(chunk.OutputIndex, "", "", chunk.ItemID, chunk.Delta)
		case "response.function_call_arguments.done":
			err = turn.completeArguments(chunk.OutputIndex, "", "", chunk.ItemID, chunk.Arguments)
		case "response.output_item.done":
			if chunk.Item.Type == "function_call" {
				err = turn.completeArguments(chunk.OutputIndex, chunk.Item.CallID, chunk.Item.Name, chunk.Item.ID, chunk.Item.Arguments.OfString)
			}
		case "response.completed", "response.incomplete":
			turn.tokens = max(turn.tokens, chunk.Response.Usage.TotalTokens)
			turn.reason = "stop"
			if chunk.Type == "response.incomplete" {
				turn.reason = "length"
			}
		case "error", "response.failed":
			return ErrUnavailable
		}
		if err != nil {
			return err
		}
	}
	if err := stream.Err(); err != nil {
		return gatewayFailure(ctx, err)
	}
	return nil
}

func normalizeFinish(reason string) string {
	switch reason {
	case "stop", "length", "content_filter", "tool_calls":
		return strings.ReplaceAll(reason, "_", "-")
	}
	return "other"
}

func (m *modelStream) text(kind, text, itemID string) error {
	if text == "" {
		return nil
	}
	if err := m.addBytes(len(text)); err != nil {
		return err
	}
	return m.emit(Event{Type: kind, Text: text, itemID: itemID})
}

func (m *modelStream) addBytes(count int) error {
	m.bytes += count
	if m.bytes > maxModelOutput {
		return errBadStream
	}
	return nil
}

func (m *modelStream) call(index int64, id, name, itemID, delta string) error {
	if err := m.addBytes(len(delta)); err != nil {
		return err
	}
	if index < 0 || index >= 256 {
		return errBadStream
	}
	call := m.calls[index]
	if call == nil {
		call = &streamedCall{}
		m.calls[index] = call
	}
	if id != "" {
		call.id = id
	}
	if name != "" {
		call.name = name
	}
	if itemID != "" {
		call.itemID = itemID
	}
	initial := !call.started && validToolID(call.id) && m.tools[call.name]
	if initial {
		call.started = true
		if err := m.emit(Event{Type: "tool-input-start", ToolID: call.id, ToolName: call.name, itemID: call.itemID}); err != nil {
			return err
		}
	}
	if initial && call.input.Len() > 0 {
		delta = call.input.String() + delta
		call.input.Reset()
	}
	if delta == "" {
		return nil
	}
	call.input.WriteString(delta)
	if call.started {
		return m.emit(Event{Type: "tool-input-delta", ToolID: call.id, ToolName: call.name, Text: delta, itemID: call.itemID})
	}
	return nil
}

func (m *modelStream) completeArguments(index int64, id, name, item, args string) error {
	if call := m.calls[index]; call != nil && call.input.Len() > 0 {
		if args == "" || call.input.String() == args {
			return m.call(index, id, name, item, "")
		}
		call.input.Reset()
	}
	return m.call(index, id, name, item, args)
}

func (m *modelStream) finish() error {
	seen := make(map[string]bool, len(m.calls))
	for _, index := range slices.Sorted(maps.Keys(m.calls)) {
		call := m.calls[index]
		if !call.started || seen[call.id] {
			continue
		}
		seen[call.id] = true
		m.reason = "tool-calls"
		input := json.RawMessage(call.input.Bytes())
		if !validObject(input) {
			if err := m.emit(Event{Type: "tool-input-error", ToolID: call.id, ToolName: call.name}); err != nil {
				return err
			}
			continue
		}
		if err := m.emit(Event{Type: "tool-call", ToolID: call.id, ToolName: call.name, Input: input, itemID: call.itemID}); err != nil {
			return err
		}
	}
	return m.emit(Event{Type: "finish", FinishReason: m.reason})
}

func wireTools(tools []Tool, responsesAPI bool) []wireObject {
	out := make([]wireObject, 0, len(tools))
	for _, tool := range tools {
		fn := wireObject{"name": tool.Name, "description": tool.Description, "parameters": tool.Parameters}
		if responsesAPI {
			fn["type"], fn["strict"] = "function", false
			out = append(out, fn)
		} else {
			out = append(out, wireObject{"type": "function", "function": fn})
		}
	}
	return out
}

func chatMessages(system string, messages []modelMessage) []wireObject {
	out := []wireObject{{"role": "system", "content": system}}
	for _, message := range messages {
		item := wireObject{"role": message.role}
		switch message.role {
		case "user":
			parts := make([]wireObject, 0, len(message.parts))
			for _, part := range message.parts {
				switch part.kind {
				case "image":
					parts = append(parts, wireObject{"type": "image_url", "image_url": wireObject{"url": part.content}})
				case "file":
					parts = append(parts, wireObject{"type": "file", "file": wireObject{"filename": pdfFilename(part.filename), "file_data": part.content}})
				default:
					parts = append(parts, wireObject{"type": "text", "text": part.content})
				}
			}
			item["content"] = parts
		case "assistant":
			var text strings.Builder
			for _, part := range message.parts {
				if part.kind == "text" {
					text.WriteString(part.content)
				}
			}
			if text.Len() != 0 {
				item["content"] = text.String()
			}
			if len(message.calls) > 0 {
				calls := make([]wireObject, 0, len(message.calls))
				for _, call := range message.calls {
					calls = append(calls, wireObject{"id": call.id, "type": "function",
						"function": wireObject{"name": call.name, "arguments": string(call.input)}})
				}
				item["tool_calls"] = calls
			}
			if len(item) == 1 {
				continue
			}
		case "tool":
			item["tool_call_id"], item["content"] = message.callID, message.parts[0].content
		}
		out = append(out, item)
	}
	return out
}

func (s *Service) responseMessages(user string, messages []modelMessage) []wireObject {
	out := make([]wireObject, 0, len(messages))
	bound := map[string]bool{}
	addRef := func(item providerItem) bool {
		if !validToolID(item.ID) || item.Seal == "" || !hmac.Equal([]byte(item.Seal), []byte(s.sealItem(user, item.ID).Seal)) {
			return false
		}
		if !bound[item.ID] {
			out = append(out, wireObject{"type": "item_reference", "id": item.ID})
			bound[item.ID] = true
		}
		return true
	}
	for _, message := range messages {
		switch message.role {
		case "user":
			parts := make([]wireObject, 0, len(message.parts))
			for _, part := range message.parts {
				switch part.kind {
				case "image":
					parts = append(parts, wireObject{"type": "input_image", "image_url": part.content, "detail": "auto"})
				case "file":
					parts = append(parts, wireObject{"type": "input_file", "filename": pdfFilename(part.filename), "file_data": part.content})
				default:
					parts = append(parts, wireObject{"type": "input_text", "text": part.content})
				}
			}
			out = append(out, wireObject{"role": "user", "content": parts})
		case "assistant":
			for _, part := range message.parts {
				if !addRef(part.item) && part.kind == "text" {
					out = append(out, wireObject{"role": "assistant", "content": part.content})
				}
			}
			for _, call := range message.calls {
				if !addRef(call.item) {
					out = append(out, wireObject{"type": "function_call", "call_id": call.id, "name": call.name, "arguments": string(call.input)})
				}
			}
		case "tool":
			out = append(out, wireObject{"type": "function_call_output", "call_id": message.callID, "output": message.parts[0].content})
		}
	}
	return out
}

func (s *Service) sealItem(user, id string) providerItem {
	mac := hmac.New(sha256.New, []byte(s.config.APIKey))
	_, _ = mac.Write([]byte("syntrofic-tex:workbench-item\x00" + user + "\x00" + id))
	return providerItem{ID: id, Seal: base64.RawURLEncoding.EncodeToString(mac.Sum(nil))}
}

func pdfFilename(value string) string {
	if value == "" || len(value) > 255 || strings.ContainsAny(value, "/\\\r\n\x00") {
		return "attachment.pdf"
	}
	return value
}
