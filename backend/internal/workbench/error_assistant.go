package workbench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

const instructions = `Diagnose one LaTeX compiler error using the numbered source. Give one short sentence and, if there is a precise remedy, call propose_fix on the smallest block of consecutive lines. Copy oldText exactly from the source without its line numbers. Preserve unrelated content and formatting. If the context does not establish a fix, explain that in one sentence.`

const maxPromptSource = 192 << 10

var fixTool = Tool{
	Name: "propose_fix", Description: "Propose a replacement for consecutive lines of the source file.",
	Parameters: json.RawMessage(`{
		"type":"object",
		"required":["path","startLine","oldText","newText"],
		"properties":{
			"path":{"type":"string"},
			"startLine":{"type":"integer","minimum":1},
			"oldText":{"type":"string"},
			"newText":{"type":"string"}
		},
		"additionalProperties":false
	}`),
}

type ErrorAssistantGateway struct {
	Configured       func() bool
	CanUse           func(context.Context, string) (bool, error)
	Remaining        func(context.Context, string) (remaining int64, reset int, metered bool, err error)
	AuditQuotaBreach func(context.Context, string, string)
	Stream           func(context.Context, string, string, string, Tool, func(text string, proposal json.RawMessage) error) error
}

type ErrorAssistant struct {
	project func(context.Context, string, string) (projects.Snapshot, error)
	gateway ErrorAssistantGateway
}

func NewErrorAssistant(source func(context.Context, string, string) (projects.Snapshot, error), gateway ErrorAssistantGateway) *ErrorAssistant {
	return &ErrorAssistant{project: source, gateway: gateway}
}

func (s *ErrorAssistant) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /project/{projectID}/ai/fix-error", func(w http.ResponseWriter, r *http.Request) {
		user, signedIn := auth.UserID(r.Context())
		if !signedIn {
			respondError(w, http.StatusUnauthorized, "authentication_required")
			return
		}
		s.fix(w, r, user)
	})
}

type compileEntry struct {
	File   string `json:"file"`
	Line   int    `json:"line"`
	Column int    `json:"column"`
	Level  string `json:"level"`
	Rule   string `json:"ruleId"`
	Raw    string `json:"raw"`
}

type suggestion struct {
	Path      string `json:"path"`
	StartLine int    `json:"startLine"`
	OldText   string `json:"oldText"`
	NewText   string `json:"newText"`
}

func (s *ErrorAssistant) fix(w http.ResponseWriter, r *http.Request, user string) {
	if !s.gateway.Configured() {
		respondError(w, http.StatusForbidden, "ai_not_configured")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	allowed, err := s.gateway.CanUse(ctx, user)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "internal")
		return
	}
	if !allowed {
		respondError(w, http.StatusForbidden, "ai_access_denied")
		return
	}
	var input struct {
		Entry compileEntry `json:"entry"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10))
	if err := decoder.Decode(&input); err != nil || !errors.Is(decoder.Decode(new(any)), io.EOF) {
		respondError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	filename := projectPath(input.Entry.File)
	if filename == "" {
		respondError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	snapshot, err := s.project(ctx, user, r.PathValue("projectID"))
	switch {
	case errors.Is(err, projects.ErrForbidden):
		respondError(w, http.StatusForbidden, "ai_access_denied")
		return
	case errors.Is(err, projects.ErrNotFound):
		respondError(w, http.StatusNotFound, "file_not_found")
		return
	case err != nil:
		respondError(w, http.StatusInternalServerError, "internal")
		return
	}
	var lines []string
	for _, file := range snapshot.Files {
		if file.Kind == "doc" && file.Path == filename {
			text := strings.ReplaceAll(string(file.Content), "\r\n", "\n")
			lines = strings.Split(text, "\n")
			break
		}
	}
	if lines == nil {
		respondError(w, http.StatusNotFound, "file_not_found")
		return
	}
	remaining, reset, metered, err := s.gateway.Remaining(ctx, user)
	if err != nil {
		slog.WarnContext(ctx, "error assistant token quota check unavailable", "error", err)
		metered = false
	}
	if metered {
		w.Header().Set("Token-RateLimit-Reset", strconv.Itoa(reset))
		w.Header().Set("Token-RateLimit-Remaining", strconv.FormatInt(max(remaining, 0), 10))
		if remaining <= 0 {
			if s.gateway.AuditQuotaBreach != nil {
				actor, _ := auth.CurrentUser(r.Context())
				s.gateway.AuditQuotaBreach(r.Context(), user, actor.Email)
			}
			w.Header().Set("RateLimit-Reset", strconv.Itoa(reset))
			respondError(w, http.StatusTooManyRequests, "ai_token_quota_exceeded")
			return
		}
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	controller := http.NewResponseController(w)
	defer func() { _ = controller.SetWriteDeadline(time.Time{}) }()
	_ = controller.SetWriteDeadline(time.Now().Add(15 * time.Second))
	_ = controller.Flush()
	encoder := json.NewEncoder(w)
	emit := func(event any) error {
		_ = controller.SetWriteDeadline(time.Now().Add(15 * time.Second))
		if err := encoder.Encode(event); err != nil {
			return err
		}
		err := controller.Flush()
		if errors.Is(err, http.ErrNotSupported) {
			return nil
		}
		return err
	}
	prompt := describe(input.Entry, filename, lines)
	err = s.gateway.Stream(ctx, user, instructions, prompt, fixTool, func(text string, proposed json.RawMessage) error {
		if text != "" {
			return emit(map[string]string{"type": "text", "text": text})
		}
		fix, ok := validateSuggestion(proposed, filename, lines)
		if !ok {
			return nil
		}
		return emit(struct {
			Type string     `json:"type"`
			Fix  suggestion `json:"fix"`
		}{"fix", fix})
	})
	end := "done"
	if err != nil {
		end = "failed"
	}
	_ = emit(map[string]string{"type": end})
}

func respondError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
}

func projectPath(logName string) string {
	if len(logName) > 4096 {
		return ""
	}
	logName = strings.TrimPrefix(logName, "/work/project/")
	logName = strings.TrimLeft(logName, "/")
	logName = strings.TrimPrefix(logName, "./")
	logName = strings.TrimPrefix(logName, "compile/")
	if logName == "." || logName == ".." || path.Clean(logName) != logName ||
		strings.HasPrefix(logName, "../") || strings.ContainsRune(logName, '\\') ||
		strings.IndexFunc(logName, unicode.IsControl) != -1 {
		return ""
	}
	return logName
}

func validateSuggestion(data json.RawMessage, filename string, lines []string) (suggestion, bool) {
	var fix suggestion
	if len(data) == 0 || len(data) > 4*maxPromptSource || json.Unmarshal(data, &fix) != nil ||
		projectPath(fix.Path) != filename || fix.StartLine < 1 || fix.StartLine > len(lines) ||
		strings.ContainsRune(fix.NewText, 0) || fix.NewText == fix.OldText {
		return suggestion{}, false
	}
	oldLines := strings.Split(fix.OldText, "\n")
	start := fix.StartLine - 1
	if len(oldLines) <= len(lines)-start && strings.Join(lines[start:start+len(oldLines)], "\n") == fix.OldText {
		fix.Path = filename
		return fix, true
	}
	best, bestDist := -1, len(lines)+1
	for i := 0; i <= len(lines)-len(oldLines); i++ {
		if strings.Join(lines[i:i+len(oldLines)], "\n") != fix.OldText {
			continue
		}
		dist := i - start
		if dist < 0 {
			dist = -dist
		}
		if dist < bestDist {
			best, bestDist = i, dist
		}
	}
	if best < 0 {
		return suggestion{}, false
	}
	fix.Path = filename
	fix.StartLine = best + 1
	return fix, true
}

func describe(entry compileEntry, filename string, lines []string) string {
	var prompt strings.Builder
	fmt.Fprintf(&prompt, "Compiler error\nFile: %s\n", filename)
	if entry.Line > 0 {
		fmt.Fprintf(&prompt, "Line: %d\n", entry.Line)
	}
	if entry.Column > 0 {
		fmt.Fprintf(&prompt, "Column: %d\n", entry.Column)
	}
	fmt.Fprintf(&prompt, "Level: %s\nRule: %s\n\nLog:\n%s\n\nSource:\n",
		entry.Level, entry.Rule, strings.TrimSpace(entry.Raw))
	row := min(max(entry.Line-1, 0), len(lines)-1)
	appendRows := func(start, end int) {
		for index := start; index < end; index++ {
			line := lines[index]
			if len(line)+16 > maxPromptSource-prompt.Len() {
				prompt.WriteString("...\n")
				return
			}
			fmt.Fprintf(&prompt, "%d: %s\n", index+1, line)
		}
	}
	if len(lines) <= 500 || entry.Line <= 0 {
		appendRows(0, len(lines))
		return prompt.String()
	}
	appendRows(0, 40)
	start := max(40, row-60)
	if start > 40 {
		prompt.WriteString("...\n")
	}
	appendRows(start, min(len(lines), row+61))
	return prompt.String()
}

// RegisterErrorAssistant exposes the single-click LaTeX error fixer endpoint on
// mux using the workbench gateway, quota checks, and audit trail.
func (s *Service) RegisterErrorAssistant(mux *http.ServeMux, source func(context.Context, string, string) (projects.Snapshot, error)) {
	NewErrorAssistant(source, ErrorAssistantGateway{
		Configured: s.Configured,
		Remaining:  s.Remaining,
		AuditQuotaBreach: func(ctx context.Context, userID, email string) {
			_ = postgres.RecordAudit(ctx, s.db, "user", userID, "ai-quota-breach", userID, email, auth.ClientIPFromContext(ctx), map[string]string{"tool": "error-assistant"})
		},
		CanUse: func(ctx context.Context, user string) (bool, error) {
			access, err := s.Access(ctx, user)
			return access.ErrorAssistant, err
		},
		Stream: func(ctx context.Context, user, system, prompt string, tool Tool, emit func(string, json.RawMessage) error) error {
			return s.StreamPrompt(ctx, user, system, prompt, []Tool{tool}, func(event Event) error {
				switch {
				case event.Type == "text-delta":
					return emit(event.Text, nil)
				case event.Type == "tool-call" && event.ToolName == tool.Name:
					return emit("", event.Input)
				default:
					return nil
				}
			})
		},
	}).Register(mux)
}
