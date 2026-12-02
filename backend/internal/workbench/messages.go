package workbench

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
)

var (
	errAttachment = errors.New("invalid AI attachment")
	errMessages   = errors.New("invalid AI messages")
	imageType     = regexp.MustCompile(`^image/[a-z0-9.+-]+$`)
	pngSignature  = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
)

type uiMessage struct {
	ID    string   `json:"id"`
	Role  string   `json:"role"`
	Parts []uiPart `json:"parts"`
}

type uiPart struct {
	Type             string          `json:"type"`
	Text             string          `json:"text"`
	URL              string          `json:"url"`
	MediaType        string          `json:"mediaType"`
	Filename         string          `json:"filename"`
	ToolName         string          `json:"toolName"`
	ToolCallID       string          `json:"toolCallId"`
	State            string          `json:"state"`
	Input            json.RawMessage `json:"input"`
	Output           json.RawMessage `json:"output"`
	ErrorText        string          `json:"errorText"`
	ProviderMetadata struct {
		Workbench providerItem `json:"workbench"`
	} `json:"providerMetadata"`
	CallProviderMetadata struct {
		Workbench providerItem `json:"workbench"`
	} `json:"callProviderMetadata"`
}

type providerItem struct {
	ID   string `json:"itemId"`
	Seal string `json:"seal"`
}

type modelPart struct {
	kind, content, filename string
	item                    providerItem
}

type modelCall struct {
	id, name string
	input    json.RawMessage
	item     providerItem
}

type modelMessage struct {
	role, callID string
	parts        []modelPart
	calls        []modelCall
}

func (p uiPart) tool() string {
	if p.Type == "dynamic-tool" {
		return p.ToolName
	}
	return strings.TrimPrefix(p.Type, "tool-")
}

func (p uiPart) isTool() bool {
	return p.Type == "dynamic-tool" || strings.HasPrefix(p.Type, "tool-")
}

func (p uiPart) hasOutput() bool {
	return p.State == "output-available" || p.State == "output-error" || p.State == "output-denied"
}

func toolCount(messages []uiMessage) int {
	calls := map[string]bool{}
	for i := len(messages) - 1; i >= 0 && messages[i].Role != "user"; i-- {
		for _, part := range messages[i].Parts {
			if part.isTool() && part.ToolCallID != "" {
				calls[part.ToolCallID] = true
			}
		}
	}
	return len(calls)
}

func validateMessages(messages []uiMessage) error {
	if len(messages) == 0 {
		return errMessages
	}
	for _, message := range messages {
		if message.Role != "user" && message.Role != "assistant" || message.Parts == nil || len(message.ID) > 160 {
			return errMessages
		}
		for _, part := range message.Parts {
			if part.Type == "" {
				return errMessages
			}
			if part.Type != "file" {
				continue
			}
			if message.Role != "user" || part.MediaType != "application/pdf" && !imageType.MatchString(part.MediaType) {
				return errAttachment
			}
			body, ok := strings.CutPrefix(part.URL, "data:"+part.MediaType+";base64,")
			if !ok || !validBase64(body) {
				return errAttachment
			}
		}
	}
	return nil
}

func validBase64(value string) bool {
	if value == "" || strings.ContainsAny(value, "\r\n") || len(value)%4 != 0 {
		return false
	}
	_, err := base64.StdEncoding.Strict().DecodeString(value)
	return err == nil
}

func knownTools(tools []Tool) map[string]bool {
	result := make(map[string]bool, len(tools))
	for _, tool := range tools {
		result[tool.Name] = true
	}
	return result
}

func modelMessages(messages []uiMessage, tools map[string]bool) ([]modelMessage, error) {
	var result []modelMessage
	for _, message := range messages {
		if message.Role == "user" {
			converted := modelMessage{role: "user"}
			for _, part := range message.Parts {
				switch part.Type {
				case "text":
					converted.parts = append(converted.parts, modelPart{kind: "text", content: part.Text})
				case "file":
					kind := "image"
					if part.MediaType == "application/pdf" {
						kind = "file"
					}
					converted.parts = append(converted.parts, modelPart{kind: kind, content: part.URL, filename: part.Filename})
				}
			}
			if len(converted.parts) != 0 {
				result = append(result, converted)
			}
			continue
		}
		assistant, err := assistantMessages(message.Parts, tools)
		if err != nil {
			return nil, err
		}
		result = append(result, assistant...)
	}
	if len(result) == 0 {
		return nil, errMessages
	}
	return result, nil
}

func assistantMessages(parts []uiPart, tools map[string]bool) ([]modelMessage, error) {
	var result, outputs []modelMessage
	var images []modelPart
	assistant := modelMessage{role: "assistant"}
	flush := func() {
		if len(assistant.parts) != 0 || len(assistant.calls) != 0 {
			result = append(result, assistant)
			result = append(result, outputs...)
			if len(images) != 0 {
				result = append(result, modelMessage{role: "user", parts: images})
			}
		}
		assistant, outputs, images = modelMessage{role: "assistant"}, nil, nil
	}
	for _, part := range parts {
		switch {
		case part.Type == "step-start":
			flush()
		case part.Type == "text" || part.Type == "reasoning":
			assistant.parts = append(assistant.parts, modelPart{kind: part.Type, content: part.Text, item: part.ProviderMetadata.Workbench})
		case part.isTool() && part.hasOutput():
			name := part.tool()
			if !tools[name] {
				continue
			}
			if !validToolID(part.ToolCallID) {
				return nil, errMessages
			}
			if len(part.Input) == 0 || part.State == "output-error" && !validObject(part.Input) {
				part.Input = json.RawMessage(`{}`)
			}
			if !validObject(part.Input) {
				return nil, errMessages
			}
			output, image, err := convertToolOutput(name, part)
			if err != nil {
				return nil, err
			}
			if image != "" {
				images = append(images, modelPart{kind: "text", content: "Rendered page for call " + part.ToolCallID + ":"},
					modelPart{kind: "image", content: image})
			}
			assistant.calls = append(assistant.calls, modelCall{id: part.ToolCallID, name: name, input: part.Input,
				item: part.CallProviderMetadata.Workbench})
			outputs = append(outputs, modelMessage{role: "tool", callID: part.ToolCallID,
				parts: []modelPart{{kind: "text", content: output}}})
		}
	}
	flush()
	return result, nil
}

func convertToolOutput(name string, part uiPart) (text, image string, err error) {
	switch part.State {
	case "output-error":
		return part.ErrorText, "", nil
	case "output-denied":
		return "The user declined the tool request.", "", nil
	}
	var plain string
	if json.Unmarshal(part.Output, &plain) == nil && len(part.Output) != 0 && part.Output[0] == '"' {
		if name == "render_pdf_page" {
			if !validBase64(plain) {
				return "", "", errAttachment
			}
			data, err := base64.StdEncoding.DecodeString(plain[:min(12, len(plain))])
			if err != nil || !bytes.HasPrefix(data, pngSignature) {
				return "", "", errAttachment
			}
			return "The page is attached below.", "data:image/png;base64," + plain, nil
		}
		return plain, "", nil
	}
	if len(part.Output) == 0 {
		return "null", "", nil
	}
	return string(part.Output), "", nil
}

func validObject(value []byte) bool {
	value = bytes.TrimSpace(value)
	return len(value) > 0 && value[0] == '{' && json.Valid(value)
}

func validToolID(value string) bool {
	return value != "" && len(value) <= 192 && !strings.ContainsAny(value, "\x00\r\n")
}

func (s *Service) chooseModel(messages []uiMessage) (model string, pdf bool) {
	useImage := false
	for _, message := range messages {
		for _, part := range message.Parts {
			if part.Type == "file" && part.MediaType == "application/pdf" {
				if s.config.PDFModel != "" {
					return s.config.PDFModel, true
				}
				return s.config.Model, true
			}
			useImage = useImage || part.Type == "file" && imageType.MatchString(part.MediaType) ||
				part.Type == "tool-render_pdf_page" && part.State == "output-available"
		}
	}
	if useImage && s.config.ImageModel != "" {
		return s.config.ImageModel, false
	}
	return s.config.Model, false
}
