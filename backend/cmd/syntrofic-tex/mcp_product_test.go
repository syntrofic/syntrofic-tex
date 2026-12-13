package main

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type mcpProductBearer struct{ token string }

func (b mcpProductBearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func TestProductProjectMCP(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_MCP_PRODUCT_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set a disposable PostgreSQL database for the project MCP product test")
	}
	ctx := t.Context()
	configureProductTestOIDC(t)
	t.Setenv("SYNTROFIC_TEX_ENABLE_GIT_BRIDGE", "true")
	t.Setenv("SYNTROFIC_TEX_GIT_BRIDGE_DIR", t.TempDir())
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
	owner := createProductTestUser(t, db, "MCP project owner")
	t.Setenv("SYNTROFIC_TEX_ADMIN_USER_IDS", owner.id)
	viewer := createProductTestUser(t, db, "MCP read-only collaborator")
	outsider := createProductTestUser(t, db, "MCP unrelated user")
	defer func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, owner.id)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id IN ($1,$2,$3)`, owner.id, viewer.id, outsider.id)
	}()
	store := projects.New(db)
	project, err := store.Create(ctx, owner.id, "Local MCP fixture", "blank")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_members(project_id,user_id,role) VALUES ($1,$2,'readOnly')`, project.ID, viewer.id); err != nil {
		t.Fatal(err)
	}
	handler, err := newProduct(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProduct(handler)
	server := httptest.NewServer(handler)
	defer server.Close()
	request := func(method, path, token string, user productTestUser) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, nil)
		if user.session != "" {
			r.AddCookie(&http.Cookie{Name: "syntrofic_tex_session", Value: user.session})
		}
		if user.csrf != "" {
			r.Header.Set("X-CSRF-Token", user.csrf)
		}
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	token := func(user productTestUser) string {
		t.Helper()
		w := request(http.MethodPost, "/oauth/personal-access-tokens", "", user)
		var result struct{ AccessToken string }
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.AccessToken == "" {
			t.Fatalf("original token endpoint returned %d", w.Code)
		}
		return result.AccessToken
	}
	ownerToken, viewerToken, outsiderToken := token(owner), token(viewer), token(outsider)
	endpoint := "/project/" + project.ID + "/mcp"
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		w := request(method, endpoint, "", productTestUser{})
		if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "POST" {
			t.Fatalf("stateless method %s returned %d", method, w.Code)
		}
	}
	if w := request(http.MethodPost, endpoint, "", owner); w.Code != http.StatusUnauthorized {
		t.Fatalf("cookie alone accessed a bearer endpoint: %d", w.Code)
	}
	if w := request(http.MethodPost, endpoint, outsiderToken, owner); w.Code != http.StatusForbidden {
		t.Fatalf("unrelated token received status %d", w.Code)
	}
	session := func(token string) *mcp.ClientSession {
		t.Helper()
		client := mcp.NewClient(&mcp.Implementation{Name: "syntrofic-local-test", Version: "1"}, nil)
		out, err := client.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint: server.URL + endpoint, HTTPClient: &http.Client{Transport: mcpProductBearer{token}}, DisableStandaloneSSE: true,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = out.Close() })
		return out
	}
	writer, reader := session(ownerToken), session(viewerToken)
	result, err := writer.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range result.Tools {
		names = append(names, tool.Name)
	}
	wantNames := strings.Fields(`accept_tracked_changes add_comment compile create_folder create_version
		delete_comment_message delete_file delete_version diff edit_comment_message edit_file get_clone_info
		get_compile_log get_output_file_link get_settings list_changes list_chat_messages list_comments list_files
		list_tracked_changes list_versions move_file read_file reject_tracked_changes reopen_comment reply_to_comment
		resolve_comment restore_file restore_project send_chat_message update_settings word_count write_file`)
	slices.Sort(names)
	if !slices.Equal(names, wantNames) {
		t.Fatalf("MCP tools differ from the pinned upstream catalogue: %v", names)
	}
	call := func(client *mcp.ClientSession, name string, args map[string]any, wantError bool) string {
		t.Helper()
		response, err := client.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || response.IsError != wantError || len(response.Content) != 1 {
			t.Fatalf("%s returned %#v, error %v", name, response, err)
		}
		return response.Content[0].(*mcp.TextContent).Text
	}
	file := "sections/引言.tex"
	call(writer, "write_file", map[string]any{"path": file, "content": "旧版本 😃"}, false)
	call(writer, "edit_file", map[string]any{"path": file, "oldString": "旧版本", "newString": "新版本", "trackChanges": true}, false)
	if _, err := db.ExecContext(ctx, `UPDATE syntrofic_tex.history_revisions SET changed_at=CURRENT_TIMESTAMP-interval '2 days'
		WHERE project_id=$1 AND version<=2`, project.ID); err != nil {
		t.Fatal(err)
	}
	if oldest := call(reader, "read_file", map[string]any{"path": "main.tex", "version": 1}, false); !strings.Contains(oldest, "\\documentclass") {
		t.Fatal("a collaborator could not read older self-hosted project history")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.account_feature_overrides(user_id,versioning,track_changes) VALUES($1,false,false)`, owner.id); err != nil {
		t.Fatal(err)
	}
	if denial := call(writer, "edit_file", map[string]any{"path": file, "oldString": "新版本", "newString": "不允许", "trackChanges": true}, true); denial != "Track changes is off for this project" {
		t.Fatalf("disabled tracking returned %q", denial)
	}
	if denial := call(reader, "read_file", map[string]any{"path": "main.tex", "version": 1}, true); !strings.Contains(denial, "full project history") {
		t.Fatalf("an owner's limited history returned %q to a collaborator", denial)
	}
	if oldest := call(writer, "read_file", map[string]any{"path": "main.tex", "version": 1}, false); !strings.Contains(oldest, "\\documentclass") {
		t.Fatal("the site administrator could not read the same saved revision")
	}
	if text := call(reader, "read_file", map[string]any{"path": file}, false); text != "新版本 😃" {
		t.Fatalf("project reader got %q", text)
	}
	call(reader, "write_file", map[string]any{"path": file, "content": "forbidden"}, true)
	call(writer, "edit_file", map[string]any{"path": file, "oldString": "old", "newString": "invalid"}, true)
	call(writer, "create_folder", map[string]any{"path": "papers/figures"}, false)
	moved := "papers/renamed.tex"
	call(writer, "move_file", map[string]any{"path": file, "newPath": moved}, false)
	if text := call(writer, "list_files", nil, false); !strings.Contains(text, moved) || strings.Contains(text, file) {
		t.Fatalf("unexpected project tree %s", text)
	}
	call(writer, "update_settings", map[string]any{"compiler": "xelatex", "mainDocument": moved}, false)
	if settings := call(reader, "get_settings", nil, false); !strings.Contains(settings, moved) || !strings.Contains(settings, "xelatex") {
		t.Fatalf("settings were not updated: %s", settings)
	}
	call(writer, "send_chat_message", map[string]any{"content": "从本地 MCP 发布"}, false)
	if text := call(reader, "list_chat_messages", nil, false); !strings.Contains(text, "从本地 MCP 发布") {
		t.Fatal("the MCP chat reader did not receive the published message")
	}
	call(writer, "delete_file", map[string]any{"path": "sections"}, false)
	var id string
	if err := db.QueryRowContext(ctx, `SELECT id FROM syntrofic_tex.git_access_tokens WHERE user_id=$1`, owner.id).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if w := request(http.MethodDelete, "/oauth/personal-access-tokens/"+id, "", owner); w.Code != http.StatusOK {
		t.Fatalf("revoke endpoint returned %d", w.Code)
	}
	if w := request(http.MethodPost, endpoint, ownerToken, productTestUser{}); w.Code != http.StatusUnauthorized {
		t.Fatalf("revoked MCP credential returned %d", w.Code)
	}
}
