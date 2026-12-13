package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestProductOriginalAIEndpoints(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_WORKBENCH_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_WORKBENCH_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	provider := httptest.NewServer(http.HandlerFunc(serveAITestGateway))
	defer provider.Close()
	configureProductTestOIDC(t)
	t.Setenv("SYNTROFIC_TEX_AI_ENABLED", "true")
	t.Setenv("SYNTROFIC_TEX_AI_BASE_URL", provider.URL+"/v1")
	t.Setenv("SYNTROFIC_TEX_AI_API_KEY", "local-fixture")
	t.Setenv("SYNTROFIC_TEX_AI_MODEL", "local-model")
	t.Setenv("SYNTROFIC_TEX_AI_API_MODE", "chat")
	t.Setenv("SYNTROFIC_TEX_AI_TOKEN_QUOTA", "150")
	ctx := t.Context()
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := postgres.Migrate(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if err := compilejobs.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	owner := createProductTestUser(t, db, "Workbench user")
	defer func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, owner.id)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id=$1`, owner.id)
	}()
	project, err := projects.New(db).Create(ctx, owner.id, "Local Workbench project", "blank")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		UPDATE syntrofic_tex.project_entries SET body=$2 WHERE project_id=$1 AND kind='doc'`,
		project.ID, "\\documentclass{article}\n\\begni{document}\n\\end{document}\n"); err != nil {
		t.Fatal(err)
	}
	handler, err := newProduct(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProduct(handler)
	send := func(method, path, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("X-CSRF-Token", owner.csrf)
		request.AddCookie(&http.Cookie{Name: "syntrofic_tex_session", Value: owner.session})
		reply := httptest.NewRecorder()
		handler.ServeHTTP(reply, request)
		return reply
	}

	access := send(http.MethodGet, "/workbench/access", "")
	if access.Code != http.StatusOK || !strings.Contains(access.Body.String(), `"errorAssistant":true`) {
		t.Fatalf("AI workbench entitlement was not exposed: %d %s", access.Code, access.Body.String())
	}
	fixPath := "/project/" + project.ID + "/ai/fix-error"
	fixBody := `{"entry":{"file":"./main.tex","line":2,"raw":"Undefined control sequence"}}`
	reply := send(http.MethodPost, fixPath, fixBody)
	if reply.Code != http.StatusOK || reply.Header().Get("Content-Type") != "application/x-ndjson" ||
		!strings.Contains(reply.Body.String(), `"type":"fix"`) || !strings.Contains(reply.Body.String(), `"type":"done"`) {
		t.Fatalf("compile-error suggestion did not stream: %d %s", reply.Code, reply.Body.String())
	}
	chatBody := `{"messages":[{"id":"local","role":"user","parts":[{"type":"text","text":"Give me a project greeting."}]}]}`
	chat := send(http.MethodPost, "/workbench/chat", chatBody)
	if chat.Code != http.StatusOK || chat.Header().Get("X-Vercel-AI-UI-Message-Stream") != "v1" ||
		chat.Header().Get("Token-RateLimit-Remaining") != "135" || !strings.Contains(chat.Body.String(), "Local model answer.") {
		t.Fatalf("original chat stream or account quota is wrong: %d %s %s",
			chat.Code, chat.Header().Get("Token-RateLimit-Remaining"), chat.Body.String())
	}

	chrome, artifact := os.Getenv("SYNTROFIC_TEX_CHROME"), os.Getenv("SYNTROFIC_TEX_FRONTEND_DIR")
	if chrome != "" && artifact != "" {
		server := httptest.NewServer(handler)
		defer server.Close()
		repo, err := filepath.Abs("../../..")
		if err != nil {
			t.Fatal(err)
		}
		browser := exec.CommandContext(ctx, "node", filepath.Join(repo, "backend", "frontend", "test-workbench.cjs"),
			filepath.Join(repo, "prototypes", "collaboration", "node_modules", "playwright-core"), chrome, server.URL, project.ID)
		browser.Env = append(os.Environ(), "SYNTROFIC_TEX_WORKBENCH_TEST_SESSION="+owner.session)
		if output, err := browser.CombinedOutput(); err != nil {
			t.Fatalf("original Workbench browser failed: %v\n%s", err, output)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.user_ai_access (user_id,enabled) VALUES ($1,false)`, owner.id); err != nil {
		t.Fatal(err)
	}
	denied := send(http.MethodPost, fixPath, fixBody)
	if denied.Code != http.StatusForbidden || !strings.Contains(denied.Body.String(), "ai_access_denied") {
		t.Fatalf("revocation did not affect the awake session: %d %s", denied.Code, denied.Body.String())
	}
}

func serveAITestGateway(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" ||
		r.Header.Get("Authorization") != "Bearer local-fixture" {
		http.NotFound(w, r)
		return
	}
	var prompt json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&prompt); err != nil {
		http.Error(w, "bad fixture request", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(choices []any, usage any) {
		item := map[string]any{
			"id": "chatcmpl-local", "object": "chat.completion.chunk", "created": 1, "model": "local-model",
			"choices": choices,
		}
		if usage != nil {
			item["usage"] = usage
		}
		raw, _ := json.Marshal(item)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
		_ = http.NewResponseController(w).Flush()
	}
	emit := func(delta map[string]any, finish any) {
		send([]any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}, nil)
	}
	emit(map[string]any{"role": "assistant", "content": "Local model answer."}, nil)
	finish := "stop"
	if strings.Contains(string(prompt), "propose_fix") {
		fix := `{"path":"main.tex","startLine":2,"oldText":"\\begni{document}","newText":"\\begin{document}"}`
		emit(map[string]any{"tool_calls": []any{map[string]any{
			"index": 0, "id": "local_fix", "type": "function",
			"function": map[string]any{"name": "propose_fix", "arguments": fix},
		}}}, nil)
		finish = "tool_calls"
	}
	emit(map[string]any{}, finish)
	send([]any{}, map[string]int{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15})
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
}
