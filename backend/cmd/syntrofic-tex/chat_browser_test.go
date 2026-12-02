package main

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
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

type chatTestUser struct {
	id      string
	session string
	csrf    string
}

func TestProductProjectChat(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_CHAT_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_CHAT_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	if err := postgres.Migrate(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if err := compilejobs.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	discovery := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/openid-configuration" {
			http.NotFound(w, r)
			return
		}
		origin := "http://" + r.Host
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer": origin, "authorization_endpoint": origin + "/authorize",
			"token_endpoint": origin + "/token", "jwks_uri": origin + "/jwks",
		})
	}))
	defer discovery.Close()
	t.Setenv("SYNTROFIC_TEX_OIDC_ISSUER", discovery.URL)
	t.Setenv("SYNTROFIC_TEX_OIDC_CLIENT_ID", "test-chat")
	t.Setenv("SYNTROFIC_TEX_OIDC_CLIENT_SECRET", "test-chat")
	t.Setenv("SYNTROFIC_TEX_OIDC_REDIRECT_URL", "http://127.0.0.1:8080/auth/callback")
	handler, err := newProduct(ctx, db)
	if err != nil {
		t.Fatal(err)
	}

	owner := createChatTestUser(t, db, "Owner")
	member := createChatTestUser(t, db, "Reader")
	restricted := createChatTestUser(t, db, "Restricted")
	outsider := createChatTestUser(t, db, "Outsider")
	project, err := projects.New(db).Create(ctx, owner.id, "Local project chat", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = db.Exec("DELETE FROM syntrofic_tex.projects WHERE id = $1", project.ID)
		_, _ = db.Exec("DELETE FROM syntrofic_tex.users WHERE id IN ($1, $2, $3, $4)", owner.id, member.id, restricted.id, outsider.id)
	}()
	execSQL := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	execSQL(`
		INSERT INTO syntrofic_tex.project_members (project_id, user_id, role)
		VALUES ($1, $2, 'readOnly'), ($1, $3, 'readOnly')`, project.ID, member.id, restricted.id)
	var readDigest, writeDigest [32]byte
	rand.Read(readDigest[:])
	rand.Read(writeDigest[:])
	execSQL(`
		INSERT INTO syntrofic_tex.project_legacy_links (project_id, read_digest, edit_digest, sealed_tokens)
		VALUES ($1, $2, $3, $2)`, project.ID, readDigest[:], writeDigest[:])
	execSQL(`
		INSERT INTO syntrofic_tex.project_legacy_members (project_id, user_id) VALUES ($1, $2)`, project.ID, restricted.id)

	path := "/project/" + project.ID + "/messages"
	request := func(user chatTestUser, method, path, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if user.session != "" {
			req.AddCookie(&http.Cookie{Name: "syntrofic_tex_session", Value: user.session})
			req.Header.Set("X-CSRF-Token", user.csrf)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != want {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, response.Code, want, response.Body)
		}
		return response
	}
	type storedMessage struct {
		ID        string `json:"id"`
		Content   string `json:"content"`
		UserID    string `json:"user_id"`
		Timestamp int64  `json:"timestamp"`
		EditedAt  *int64 `json:"edited_at"`
	}
	list := func(user chatTestUser, query string) []storedMessage {
		t.Helper()
		response := request(user, http.MethodGet, path+query, "", http.StatusOK)
		var messages []storedMessage
		if err := json.Unmarshal(response.Body.Bytes(), &messages); err != nil {
			t.Fatal(err)
		}
		return messages
	}

	request(chatTestUser{}, http.MethodGet, path, "", http.StatusUnauthorized)
	request(outsider, http.MethodGet, path, "", http.StatusNotFound)
	request(restricted, http.MethodGet, path, "", http.StatusForbidden)
	request(restricted, http.MethodPost, path, `{"content":"blocked"}`, http.StatusForbidden)
	request(chatTestUser{session: owner.session}, http.MethodPost, path, `{"content":"CSRF required"}`, http.StatusForbidden)
	request(owner, http.MethodPost, path, `{"content":""}`, http.StatusBadRequest)
	request(owner, http.MethodPost, path, `{"content":"作者的消息🧪","client_id":"browser-owner"}`, http.StatusNoContent)
	request(member, http.MethodPost, path, `{"content":"直接受邀的只读成员"}`, http.StatusNoContent)

	latest := list(member, "?limit=1")
	if len(latest) != 1 || latest[0].UserID != member.id {
		t.Fatalf("unexpected latest page: %+v", latest)
	}
	before := list(member, fmt.Sprintf("?limit=1&before=%d", latest[0].Timestamp))
	if len(before) != 1 || before[0].Content != "作者的消息🧪" || before[0].UserID != owner.id {
		t.Fatalf("unexpected preceding page: %+v", before)
	}
	id := path + "/" + before[0].ID
	request(member, http.MethodPost, id+"/edit", `{"content":"blocked"}`, http.StatusForbidden)
	request(member, http.MethodDelete, id, "", http.StatusForbidden)
	request(owner, http.MethodPost, id+"/edit", `{"content":"作者已编辑"}`, http.StatusNoContent)
	updated := list(member, "")
	if len(updated) != 2 || updated[1].Content != "作者已编辑" || updated[1].EditedAt == nil {
		t.Fatalf("edited message not persisted: %+v", updated)
	}
	request(owner, http.MethodDelete, id, "", http.StatusNoContent)
	if remaining := list(member, ""); len(remaining) != 1 || remaining[0].ID != latest[0].ID {
		t.Fatalf("chat deletion was not persisted: %+v", remaining)
	}

	execSQL(`UPDATE syntrofic_tex.project_chat_send_limits SET messages=100 WHERE user_id=$1`, owner.id)
	request(owner, http.MethodPost, path, `{"content":"rate limited"}`, http.StatusTooManyRequests)
	execSQL(`UPDATE syntrofic_tex.project_chat_send_limits SET started_at=CURRENT_TIMESTAMP - interval '2 minutes' WHERE user_id=$1`, owner.id)
	request(owner, http.MethodPost, path, `{"content":"a fresh sending window"}`, http.StatusNoContent)

	chrome := os.Getenv("SYNTROFIC_TEX_CHROME")
	if chrome == "" || os.Getenv("SYNTROFIC_TEX_FRONTEND_DIR") == "" {
		return
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	repo, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	browser := exec.CommandContext(ctx, "node",
		filepath.Join(repo, "backend", "frontend", "test-chat.cjs"),
		filepath.Join(repo, "prototypes", "collaboration", "node_modules", "playwright-core"),
		chrome, server.URL, project.ID)
	browser.Env = append(os.Environ(),
		"SYNTROFIC_TEX_CHAT_TEST_OWNER="+owner.session,
		"SYNTROFIC_TEX_CHAT_TEST_MEMBER="+member.session,
		"SYNTROFIC_TEX_CHAT_TEST_RESTRICTED="+restricted.session)
	if output, err := browser.CombinedOutput(); err != nil {
		t.Fatalf("original chat browser flow failed: %v\n%s", err, output)
	}
}

func createChatTestUser(t *testing.T, db *sql.DB, name string) chatTestUser {
	t.Helper()
	var id [12]byte
	var entropy [32]byte
	rand.Read(id[:])
	rand.Read(entropy[:])
	user := chatTestUser{id: hex.EncodeToString(id[:]), session: base64.RawURLEncoding.EncodeToString(entropy[:])}
	csrf := sha256.Sum256([]byte("syntrofic-tex:csrf:" + user.session))
	user.csrf = hex.EncodeToString(csrf[:])
	_, err := db.ExecContext(t.Context(), `
		INSERT INTO syntrofic_tex.users (id, issuer, subject, email, first_name)
		VALUES ($1, 'chat-test', $1, $1 || '@example.test', $2)`, user.id, name)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte(user.session))
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO syntrofic_tex.sessions (token_hash, user_id, expires_at)
		VALUES ($1, $2, CURRENT_TIMESTAMP + interval '1 hour')`, hash[:], user.id)
	if err != nil {
		t.Fatal(err)
	}
	return user
}
