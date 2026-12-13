package workbench

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
)

type uiStream struct {
	w          http.ResponseWriter
	controller *http.ResponseController
	user       string
	service    *Service
	budget     int
}

func (s *uiStream) data(data []byte) error {
	line := make([]byte, 0, len(data)+8)
	line = append(line, "data: "...)
	line = append(line, data...)
	line = append(line, '\n', '\n')
	if _, err := s.w.Write(line); err != nil {
		return err
	}
	return s.controller.Flush()
}

func (s *uiStream) event(kind string, body wireObject) error {
	if body == nil {
		body = wireObject{}
	}
	body["type"] = kind
	encoded, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return s.data(encoded)
}

func (s *uiStream) metadata(item string, destination wireObject) {
	if validToolID(item) {
		destination["providerMetadata"] = wireObject{"workbench": s.service.sealItem(s.user, item)}
	}
}

type textSection struct {
	id, kind, item string
	text           strings.Builder
}

type uiStep struct {
	stream      *uiStream
	serverTools map[string]serverTool
	parts       map[string]*textSection
	ordered     []*textSection
	allowed     map[string]bool
	calls       []modelCall
	finish      string
}

func (step *uiStep) emit(event Event) error {
	switch event.Type {
	case "reasoning-start":
		_, err := step.openPart("reasoning", event.itemID)
		return err
	case "text-delta", "reasoning-delta":
		return step.text(event)
	case "finish":
		step.finish = event.FinishReason
		return nil
	}
	if event.Type == "tool-input-start" {
		if _, decided := step.allowed[event.ToolID]; !decided {
			step.allowed[event.ToolID] = step.stream.budget > 0
			if step.allowed[event.ToolID] {
				step.stream.budget--
			}
		}
	}
	if !step.allowed[event.ToolID] {
		return nil
	}
	executed := step.serverTools[event.ToolName] != nil
	body := wireObject{"toolCallId": event.ToolID}
	switch event.Type {
	case "tool-input-start":
		body["toolName"] = event.ToolName
		if executed {
			body["providerExecuted"] = true
		}
		step.stream.metadata(event.itemID, body)
		return step.stream.event("tool-input-start", body)
	case "tool-input-delta":
		body["inputTextDelta"] = event.Text
		return step.stream.event("tool-input-delta", body)
	case "tool-input-error":
		body["toolName"], body["input"], body["errorText"] = event.ToolName, nil, "Invalid tool arguments."
		if executed {
			body["providerExecuted"] = true
		}
		return step.stream.event("tool-input-error", body)
	case "tool-call":
		call := modelCall{id: event.ToolID, name: event.ToolName, input: event.Input}
		if validToolID(event.itemID) {
			call.item = step.stream.service.sealItem(step.stream.user, event.itemID)
		}
		step.calls = append(step.calls, call)
		body["toolName"], body["input"] = event.ToolName, event.Input
		if executed {
			body["providerExecuted"] = true
		}
		step.stream.metadata(event.itemID, body)
		return step.stream.event("tool-input-available", body)
	}
	return nil
}

func (step *uiStep) text(event Event) error {
	kind := strings.TrimSuffix(event.Type, "-delta")
	part, err := step.openPart(kind, event.itemID)
	if err != nil {
		return err
	}
	part.text.WriteString(event.Text)
	return step.stream.event(event.Type, wireObject{"id": part.id, "delta": event.Text})
}

func (step *uiStep) openPart(kind, item string) (*textSection, error) {
	key := kind + ":" + item
	part := step.parts[key]
	if part == nil {
		part = &textSection{id: newID(), kind: kind, item: item}
		step.parts[key] = part
		step.ordered = append(step.ordered, part)
		fields := wireObject{"id": part.id}
		step.stream.metadata(item, fields)
		if err := step.stream.event(kind+"-start", fields); err != nil {
			return nil, err
		}
	}
	return part, nil
}

func (step *uiStep) closeParts() (modelMessage, error) {
	result := modelMessage{role: "assistant", calls: step.calls}
	for _, part := range step.ordered {
		model := modelPart{kind: part.kind, content: part.text.String()}
		fields := wireObject{"id": part.id}
		if validToolID(part.item) {
			model.item = step.stream.service.sealItem(step.stream.user, part.item)
			fields["providerMetadata"] = wireObject{"workbench": model.item}
		}
		result.parts = append(result.parts, model)
		if err := step.stream.event(part.kind+"-end", fields); err != nil {
			return result, err
		}
	}
	return result, nil
}

func (s *Service) runChat(ctx context.Context, ui *uiStream, model, system string, messages []modelMessage, tools []Tool, serverTools map[string]serverTool) (string, error) {
	for {
		if err := ui.event("start-step", nil); err != nil {
			return "", err
		}
		step := uiStep{stream: ui, serverTools: serverTools, parts: make(map[string]*textSection), allowed: make(map[string]bool)}
		runErr := s.stream(ctx, ui.user, model, system, messages, tools, step.emit)
		assistant, err := step.closeParts()
		if runErr != nil {
			return "", runErr
		}
		if err != nil {
			return "", err
		}
		waitForBrowser := false
		outputs := []modelMessage{}
		for _, call := range step.calls {
			server, ok := serverTools[call.name]
			if !ok {
				waitForBrowser = true
				continue
			}
			result := server(ctx, call.input)
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if err := ui.event("tool-output-available", wireObject{
				"toolCallId": call.id, "output": result.output, "providerExecuted": true,
			}); err != nil {
				return "", err
			}
			outputs = append(outputs, modelMessage{role: "tool", callID: call.id,
				parts: []modelPart{{kind: "text", content: result.text}}})
		}
		if err := ui.event("finish-step", nil); err != nil {
			return "", err
		}
		if waitForBrowser || len(outputs) == 0 || ui.budget <= 0 {
			return step.finish, nil
		}
		if ui.user != "" && s.config.TokenQuota > 0 {
			remaining, _, limited, err := s.Remaining(ctx, ui.user)
			if err != nil {
				return "", err
			}
			if limited && remaining <= 0 {
				return "", errQuotaExceeded
			}
		}
		messages = append(messages, assistant)
		messages = append(messages, outputs...)
	}
}

func newID() string {
	var random [16]byte
	_, _ = rand.Read(random[:])
	return hex.EncodeToString(random[:])
}
