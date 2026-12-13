package collab_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/collab"
	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestProjectChatLifecycleModerationAndClientAPI(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_CHAT_TEST_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_DATABASE_URL to run PostgreSQL chat tests")
	}

	ctx := t.Context()
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := postgres.Migrate(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}

	oidc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := "http://" + r.Host
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer":                 origin,
			"authorization_endpoint": origin + "/authorize",
			"token_endpoint":         origin + "/token",
			"jwks_uri":               origin + "/jwks",
		})
	}))
	defer oidc.Close()

	identity, err := iam.New(ctx, db, iam.Config{
		Issuer:       oidc.URL,
		ClientID:     "test-chat",
		ClientSecret: "secret",
		RedirectURL:  "http://127.0.0.1:8080/auth/callback",
	})
	if err != nil {
		t.Fatal(err)
	}

	seedUser := func(first, last, email string) (string, string) {
		t.Helper()
		var raw [32]byte
		_, _ = rand.Read(raw[:])
		id := hex.EncodeToString(raw[:12])
		token := base64.RawURLEncoding.EncodeToString(raw[:])
		if _, err := db.ExecContext(ctx, `
			INSERT INTO syntrofic_tex.users (id, issuer, subject, email, first_name, last_name)
			VALUES ($1, 'chat-test', $1, $2, $3, $4)`, id, email, first, last); err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256([]byte(token))
		if _, err := db.ExecContext(ctx, `
			INSERT INTO syntrofic_tex.sessions (token_hash, user_id, expires_at)
			VALUES ($1, $2, CURRENT_TIMESTAMP + interval '1 hour')`, digest[:], id); err != nil {
			t.Fatal(err)
		}
		return id, token
	}

	owner, ownerToken := seedUser("Alice", "Owner", "alice@example.com")
	editor, editorToken := seedUser("", "", "bob@example.com")
	legacyUser, legacyToken := seedUser("Legacy", "Reader", "legacy@example.com")
	stranger, strangerToken := seedUser("Eve", "Stranger", "eve@example.com")

	projectSvc := projects.New(db)
	project, err := projectSvc.Create(ctx, owner, "Chat Project", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE id = $1`, project.ID)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id IN ($1, $2, $3, $4)`, owner, editor, legacyUser, stranger)
	})

	if _, err := db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_members (project_id, user_id, role)
		VALUES ($1, $2, 'readAndWrite'), ($1, $3, 'readOnly')`, project.ID, editor, legacyUser); err != nil {
		t.Fatal(err)
	}
	readDigest := sha256.Sum256([]byte(project.ID + "r"))
	editDigest := sha256.Sum256([]byte(project.ID + "w"))
	if _, err := db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_legacy_links (project_id, read_digest, edit_digest, sealed_tokens)
		VALUES ($1, $2, $3, $2)`, project.ID, readDigest[:], editDigest[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_legacy_members (project_id, user_id)
		VALUES ($1, $2)`, project.ID, legacyUser); err != nil {
		t.Fatal(err)
	}

	type publishedEvent struct {
		project string
		event   string
		payload any
	}
	var events []publishedEvent
	chatSvc := collab.NewChatService(db, func(_ context.Context, projectID, event string, args ...any) {
		var payload any
		if len(args) > 0 {
			payload = args[0]
		}
		events = append(events, publishedEvent{project: projectID, event: event, payload: payload})
	})

	mux := http.NewServeMux()
	chatSvc.Register(mux)
	app := identity.Middleware(mux)

	doReq := func(method, path, token, body string, want int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if token != "" {
			req.AddCookie(&http.Cookie{Name: "syntrofic_tex_session", Value: token})
		}
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		app.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("%s %s: got %d, want %d (%s)", method, path, res.Code, want, res.Body.String())
		}
		return res.Body.Bytes()
	}

	base := "/project/" + project.ID + "/messages"

	// Auth & validation guards.
	doReq("GET", base, "", "", http.StatusUnauthorized)
	doReq("GET", "/project/not-an-objectid/messages", ownerToken, "", http.StatusNotFound)
	doReq("GET", base, strangerToken, "", http.StatusNotFound)
	doReq("GET", base, legacyToken, "", http.StatusForbidden)
	doReq("GET", base+"?limit=0", ownerToken, "", http.StatusBadRequest)
	doReq("GET", base+"?before=-1", ownerToken, "", http.StatusBadRequest)
	doReq("POST", base, ownerToken, `{"content":""}`, http.StatusBadRequest)
	doReq("POST", base, ownerToken, `{"content":"bad\u0000nul"}`, http.StatusBadRequest)
	doReq("POST", base, ownerToken, `{"content":"`+strings.Repeat("a", 10*1024+1)+`"}`, http.StatusBadRequest)

	// Send messages and verify monotonic distinct timestamps.
	doReq("POST", base, ownerToken, `{"content":"Hello from owner","client_id":"cid-1"}`, http.StatusNoContent)
	doReq("POST", base, editorToken, `{"content":"Reply from editor"}`, http.StatusNoContent)
	if len(events) != 2 || events[0].event != "new-chat-message" || events[1].event != "new-chat-message" {
		t.Fatalf("unexpected events after send: %+v", events)
	}

	type wireMsg struct {
		ID        string `json:"id"`
		UserID    string `json:"user_id"`
		Timestamp int64  `json:"timestamp"`
		EditedAt  *int64 `json:"edited_at"`
		Content   string `json:"content"`
	}
	var listed []wireMsg
	if err := json.Unmarshal(doReq("GET", base+"?limit=10", ownerToken, "", http.StatusOK), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 2 || listed[0].Content != "Reply from editor" || listed[1].Content != "Hello from owner" {
		t.Fatalf("unexpected message order: %+v", listed)
	}
	if listed[0].Timestamp <= listed[1].Timestamp {
		t.Fatalf("timestamps not strictly monotonic: %d <= %d", listed[0].Timestamp, listed[1].Timestamp)
	}

	// Pagination via before=timestamp.
	var older []wireMsg
	if err := json.Unmarshal(doReq("GET", base+"?before="+strconv.FormatInt(listed[0].Timestamp, 10), ownerToken, "", http.StatusOK), &older); err != nil {
		t.Fatal(err)
	}
	if len(older) != 1 || older[0].ID != listed[1].ID {
		t.Fatalf("pagination returned %+v", older)
	}

	editorMsgID := listed[0].ID
	ownerMsgID := listed[1].ID

	// Edit permissions & client_id rejection on edit.
	doReq("POST", base+"/"+editorMsgID+"/edit", editorToken, `{"content":"x","client_id":"bad"}`, http.StatusBadRequest)
	doReq("POST", base+"/"+editorMsgID+"/edit", ownerToken, `{"content":"Owner cannot edit Bob"}`, http.StatusForbidden)
	doReq("POST", base+"/"+editorMsgID+"/edit", editorToken, `{"content":"Edited by Bob"}`, http.StatusNoContent)

	if err := json.Unmarshal(doReq("GET", base, ownerToken, "", http.StatusOK), &listed); err != nil {
		t.Fatal(err)
	}
	if listed[0].Content != "Edited by Bob" || listed[0].EditedAt == nil || *listed[0].EditedAt < listed[0].Timestamp {
		t.Fatalf("edit did not persist edited_at >= timestamp: %+v", listed[0])
	}

	// Delete permissions: non-owner cannot delete owner's message, but owner CAN moderate/delete editor's and orphaned messages.
	doReq("DELETE", base+"/"+ownerMsgID, editorToken, "", http.StatusForbidden)
	doReq("DELETE", base+"/"+editorMsgID, ownerToken, "", http.StatusNoContent)

	var orphanRaw [12]byte
	_, _ = rand.Read(orphanRaw[:])
	orphanID := hex.EncodeToString(orphanRaw[:])
	if _, err := db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_chat_messages (project_id, id, user_id, content, sent_at)
		VALUES ($1, $2, NULL, 'Orphaned message', $3)`, project.ID, orphanID, listed[0].Timestamp+10); err != nil {
		t.Fatal(err)
	}
	doReq("DELETE", base+"/"+orphanID, editorToken, "", http.StatusForbidden)
	doReq("DELETE", base+"/"+orphanID, ownerToken, "", http.StatusNoContent)

	// Programmatic client methods (Messages & Send) + rate limiting.
	if err := chatSvc.Send(ctx, editor, project.ID, ""); !errors.Is(err, projects.ErrInvalid) {
		t.Fatalf("empty Send = %v", err)
	}
	if err := chatSvc.Send(ctx, editor, project.ID, "Via programmatic Send"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	neg := int64(-1)
	if _, err := chatSvc.Messages(ctx, owner, project.ID, &neg); !errors.Is(err, projects.ErrInvalid) {
		t.Fatalf("negative before Messages = %v", err)
	}
	page, err := chatSvc.Messages(ctx, owner, project.ID, nil)
	if err != nil || len(page.Messages) != 2 {
		t.Fatalf("Messages = (%+v, %v)", page, err)
	}
	if page.Messages[0].Author == nil || *page.Messages[0].Author != "bob@example.com" {
		t.Fatalf("email-only author = %v", page.Messages[0].Author)
	}
	if page.Messages[1].Author == nil || *page.Messages[1].Author != "Alice Owner <alice@example.com>" {
		t.Fatalf("named author = %v", page.Messages[1].Author)
	}

	// Exhaust send rate limit (100/minute) and confirm 429 Too Many Requests.
	if _, err := db.ExecContext(ctx, `
		UPDATE syntrofic_tex.project_chat_send_limits
		SET started_at = CURRENT_TIMESTAMP, messages = 100
		WHERE user_id = $1`, editor); err != nil {
		t.Fatal(err)
	}
	doReq("POST", base, editorToken, `{"content":"Rate limited"}`, http.StatusTooManyRequests)
}
