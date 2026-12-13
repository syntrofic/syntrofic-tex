package workbench

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"unicode"
)

const (
	compactAtTokens = 100000
	keepTurnTokens  = 20000
	toolOutputLimit = 2000
)

const summaryPrompt = `Summarize the earlier part of a conversation between a user and a LaTeX assistant. Use Markdown sections for the goal, instructions, proposed or accepted edits, findings and unfinished work. Keep document paths, line numbers, LaTeX commands, labels and citation keys exact. State only what the transcript shows and use the user's language.`

type compaction struct {
	messages []uiMessage
	summary  string
	upTo     string
}

func condenseOutputs(messages []uiMessage) []uiMessage {
	copyMessages := slices.Clone(messages)
	lastUser := len(messages) - 1
	for lastUser >= 0 && messages[lastUser].Role != "user" {
		lastUser--
	}
	budget := keepTurnTokens
	for i := len(copyMessages) - 1; i >= 0; i-- {
		if copyMessages[i].Role != "assistant" {
			continue
		}
		copyMessages[i].Parts = slices.Clone(copyMessages[i].Parts)
		parts := copyMessages[i].Parts
		for j := len(parts) - 1; j >= 0; j-- {
			part := &parts[j]
			if !part.isTool() || part.State != "output-available" || part.tool() == "render_pdf_page" {
				continue
			}
			count := estimateTokens(string(part.Output))
			if i > lastUser || count <= budget {
				budget = max(0, budget-count)
				continue
			}
			budget = 0
			part.Output, _ = json.Marshal(condensedToolOutput(part.tool(), part.Input, part.Output))
		}
	}
	return copyMessages
}

func condensedToolOutput(name string, rawInput, rawOutput json.RawMessage) string {
	var in map[string]any
	_ = json.Unmarshal(rawInput, &in)
	str := func(k string) string {
		v, _ := in[k].(string)
		return v
	}
	switch name {
	case "get_file", "get_lines", "find_in_file":
		if p := str("path"); p != "" {
			return "The file " + p + " was read in an earlier turn and may have changed. Read it again if needed."
		}
		return "The file was read in an earlier turn and may have changed. Read it again if needed."
	case "web_fetch":
		if u := str("url"); u != "" {
			return "The page " + u + " was read in an earlier turn. Open it again if needed."
		}
		return "The page was read in an earlier turn. Open it again if needed."
	case "run_compile", "get_problems":
		var out map[string]any
		if json.Unmarshal(rawOutput, &out) == nil && out != nil {
			for _, key := range []string{"errors", "warnings", "problems"} {
				items, ok := out[key].([]any)
				if !ok {
					continue
				}
				for _, item := range items {
					if m, ok := item.(map[string]any); ok {
						delete(m, "raw")
					}
				}
			}
			if cleaned, err := json.Marshal(out); err == nil {
				return clipRunes(string(cleaned), toolOutputLimit)
			}
		}
	}
	return clipRunes(string(rawOutput), toolOutputLimit)
}

func (s *Service) compactHistory(ctx context.Context, user string, messages []uiMessage, earlier string) *compaction {
	total := estimateTokens(earlier)
	counts := make([]int, len(messages))
	for i, message := range messages {
		for _, part := range message.Parts {
			switch {
			case part.Type == "file" || part.tool() == "render_pdf_page":
				counts[i] += 1500
			case part.isTool():
				counts[i] += estimateTokens(string(part.Input)) + estimateTokens(string(part.Output)) + estimateTokens(part.ErrorText)
			default:
				counts[i] += estimateTokens(part.Text)
			}
		}
		total += counts[i]
	}
	if total < compactAtTokens {
		return nil
	}
	cut, tail := 0, 0
	for i := len(messages) - 1; i > 0; i-- {
		tail += counts[i]
		if messages[i].Role != "user" {
			continue
		}
		if cut != 0 && tail > keepTurnTokens {
			break
		}
		cut = i
	}
	if cut == 0 || messages[cut-1].ID == "" {
		return nil
	}
	transcript := summarizeTranscript(messages[:cut], earlier)
	var summary strings.Builder
	if err := s.StreamPrompt(ctx, user, summaryPrompt, transcript, nil, func(event Event) error {
		if event.Type == "text-delta" {
			summary.WriteString(event.Text)
		}
		return nil
	}); err != nil {
		return nil
	}
	if result := strings.TrimSpace(summary.String()); result != "" {
		return &compaction{messages: messages[cut:], summary: result, upTo: messages[cut-1].ID}
	}
	return nil
}

func summarizeTranscript(messages []uiMessage, earlier string) string {
	var text strings.Builder
	if earlier != "" {
		text.WriteString("Summary before this transcript:\n" + earlier + "\n\n")
	}
	for _, message := range messages {
		text.WriteString("## " + message.Role + "\n")
		for _, part := range message.Parts {
			switch {
			case part.Type == "text":
				text.WriteString(part.Text + "\n")
			case part.Type == "file":
				text.WriteString("[furnished file: " + part.MediaType + "]\n")
			case part.isTool():
				text.WriteString("[tool " + part.tool() + " " + string(part.Input) + "]")
				if part.tool() == "render_pdf_page" {
					text.WriteString(" [rendered PDF page]\n")
				} else {
					text.WriteString(" " + clipRunes(string(part.Output)+part.ErrorText, toolOutputLimit) + "\n")
				}
			}
		}
	}
	return text.String()
}

func estimateTokens(text string) int {
	multibyte, other := 0, 0
	for _, character := range text {
		if unicode.Is(unicode.Han, character) || unicode.Is(unicode.Hangul, character) ||
			unicode.Is(unicode.Hiragana, character) || unicode.Is(unicode.Katakana, character) {
			multibyte++
		} else {
			other++
		}
	}
	return multibyte + (other+3)/4
}

func clipRunes(text string, limit int) string {
	i := 0
	for offset := range text {
		if i == limit {
			return text[:offset]
		}
		i++
	}
	return text
}
