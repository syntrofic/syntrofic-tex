package workbench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestFixErrorStreamsOnlyMatchingSuggestions(t *testing.T) {
	snapshot := projects.Snapshot{Files: []projects.SnapshotFile{
		{Path: "论文/main.tex", Kind: "doc", Content: []byte("\\documentclass{article}\r\n\\begni{document}\r\n\\end{document}\r\n")},
		{Path: "附件.tex", Kind: "doc", Content: []byte("A separate file")},
	}}
	source := func(_ context.Context, user, project string) (projects.Snapshot, error) {
		if user != "reader" || project != "current" {
			return projects.Snapshot{}, projects.ErrForbidden
		}
		return snapshot, nil
	}
	gateway := ErrorAssistantGateway{
		Configured: func() bool { return true },
		CanUse:     func(context.Context, string) (bool, error) { return true, nil },
		Remaining:  func(context.Context, string) (int64, int, bool, error) { return 30, 60, true, nil },
		Stream: func(_ context.Context, user, system, prompt string, tool Tool, emit func(string, json.RawMessage) error) error {
			if user != "reader" || tool.Name != "propose_fix" || system == "" ||
				!strings.Contains(prompt, "2: \\begni{document}") || strings.Contains(prompt, "A separate file") {
				t.Fatal("gateway did not get the specific project source and log")
			}
			_ = emit("Fix the misspelled environment command.", nil)
			_ = emit("", json.RawMessage(`{"path":"附件.tex","startLine":1,"oldText":"A separate file","newText":"wrong file"}`))
			_ = emit("", json.RawMessage(`{"path":"论文/main.tex","startLine":2,"oldText":"unstable line","newText":"wrong version"}`))
			return emit("", json.RawMessage(`{"path":"./论文/main.tex","startLine":2,"oldText":"\\begni{document}","newText":"\\begin{document}"}`))
		},
	}
	service := NewErrorAssistant(source, gateway)
	request := httptest.NewRequest("POST", "/project/current/ai/fix-error",
		strings.NewReader(`{"entry":{"file":"compile/论文/main.tex","line":2,"level":"error","raw":"Undefined control sequence"}}`))
	request.SetPathValue("projectID", "current")
	response := httptest.NewRecorder()
	service.fix(response, request, "reader")
	events := strings.Split(strings.TrimSpace(response.Body.String()), "\n")
	if response.Code != 200 || response.Header().Get("Content-Type") != "application/x-ndjson" ||
		response.Header().Get("Token-RateLimit-Remaining") != "30" || !response.Flushed || len(events) != 3 {
		t.Fatalf("unexpected stream: %d %s", response.Code, response.Body.String())
	}
	var fixed struct {
		Type string     `json:"type"`
		Fix  suggestion `json:"fix"`
	}
	if err := json.Unmarshal([]byte(events[1]), &fixed); err != nil || fixed.Type != "fix" ||
		fixed.Fix.Path != "论文/main.tex" || fixed.Fix.NewText != "\\begin{document}" {
		t.Fatalf("wrong accepted suggestion: %s (%v)", events[1], err)
	}
	if events[2] != `{"type":"done"}` {
		t.Fatalf("missing terminal event: %q", events[2])
	}
}

func TestFixErrorStopsBeforeGatewayForInvalidAccessAndQuota(t *testing.T) {
	service := NewErrorAssistant(func(_ context.Context, user, project string) (projects.Snapshot, error) {
		if user == "owner" {
			return projects.Snapshot{Files: []projects.SnapshotFile{{Path: "main.tex", Kind: "doc"}}}, nil
		}
		return projects.Snapshot{}, projects.ErrForbidden
	}, ErrorAssistantGateway{
		Configured: func() bool { return true },
		CanUse:     func(context.Context, string) (bool, error) { return true, nil },
		Remaining:  func(context.Context, string) (int64, int, bool, error) { return 0, 20, true, nil },
		Stream: func(context.Context, string, string, string, Tool, func(string, json.RawMessage) error) error {
			t.Fatal("invalid request reached the model")
			return nil
		},
	})
	for _, test := range []struct {
		user, filename string
		status         int
	}{
		{"outsider", "main.tex", http.StatusForbidden},
		{"owner", "../main.tex", http.StatusBadRequest},
		{"owner", "missing.tex", http.StatusNotFound},
		{"owner", "main.tex", http.StatusTooManyRequests},
	} {
		response := httptest.NewRecorder()
		body := `{"entry":{"file":"` + test.filename + `"}}`
		request := httptest.NewRequest("POST", "/project/project/ai/fix-error", strings.NewReader(body))
		request.SetPathValue("projectID", "project")
		service.fix(response, request, test.user)
		if response.Code != test.status {
			t.Errorf("%s %s returned %d, want %d", test.user, test.filename, response.Code, test.status)
		}
	}
}

func TestDescribeLargeFileWithoutLineAndRelocateFix(t *testing.T) {
	lines := make([]string, 600)
	for i := range lines {
		lines[i] = fmt.Sprintf("line content %d", i+1)
	}
	prompt := describe(compileEntry{File: "main.tex", Level: "error", Raw: "Missing $"}, "main.tex", lines)
	if strings.Contains(prompt, "Line: 0") || strings.Contains(prompt, "Column: 0") {
		t.Fatalf("unexpected zero line/column in prompt:\n%s", prompt)
	}
	if !strings.Contains(prompt, "599: line content 599") {
		t.Fatalf("expected full file beyond line 61 when entry.Line == 0")
	}

	relocated, ok := validateSuggestion(
		json.RawMessage(`{"path":"main.tex","startLine":5,"oldText":"line content 3","newText":"fixed 3"}`),
		"main.tex", lines,
	)
	if !ok || relocated.StartLine != 3 {
		t.Fatalf("expected relocated startLine=3, got ok=%v fix=%+v", ok, relocated)
	}
}

func TestFixErrorFailsOpenWhenQuotaCheckErrors(t *testing.T) {
	service := NewErrorAssistant(func(context.Context, string, string) (projects.Snapshot, error) {
		return projects.Snapshot{Files: []projects.SnapshotFile{{Path: "main.tex", Kind: "doc", Content: []byte("ok\n")}}}, nil
	}, ErrorAssistantGateway{
		Configured: func() bool { return true },
		CanUse:     func(context.Context, string) (bool, error) { return true, nil },
		Remaining: func(context.Context, string) (int64, int, bool, error) {
			return 0, 0, false, errors.New("db hiccup")
		},
		Stream: func(_ context.Context, _, _, _ string, _ Tool, emit func(string, json.RawMessage) error) error {
			return emit("Looks fine.", nil)
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/project/p1/ai/fix-error", strings.NewReader(`{"entry":{"file":"main.tex","raw":"warn"}}`))
	req.SetPathValue("projectID", "p1")
	res := httptest.NewRecorder()
	service.fix(res, req, "owner")
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "Looks fine.") {
		t.Fatalf("expected fail-open stream, got %d %s", res.Code, res.Body.String())
	}
}
