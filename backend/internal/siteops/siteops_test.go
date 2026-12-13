package siteops

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

func TestMaintenanceExemptAndNegotiation(t *testing.T) {
	for _, allowed := range []struct {
		method string
		target string
	}{
		{http.MethodGet, "/auth/callback"},
		{http.MethodGet, "/status"},
		{http.MethodGet, "/logout"},
		{http.MethodPost, "/logout"},
		{http.MethodGet, "/admin"},
		{http.MethodPost, "/admin/openEditor"},
		{http.MethodGet, "/socket.io/1/"},
		{http.MethodGet, "/login?redir=%2Fadmin"},
		{http.MethodGet, "/login?redir=%2Fadmin%2Fuser"},
		{http.MethodGet, "/js/bundle.js"},
		{http.MethodGet, "/mask-favicon.svg"},
	} {
		req := httptest.NewRequest(allowed.method, allowed.target, nil)
		if !maintenanceExempt(req, "/auth/callback") {
			t.Fatalf("expected %s %s to be exempt during maintenance", allowed.method, allowed.target)
		}
	}

	for _, blocked := range []struct {
		method string
		target string
	}{
		{http.MethodGet, "/git/0123456789abcdef01234567/info/refs"},
		{http.MethodPost, "/git/0123456789abcdef01234567/git-receive-pack"},
		{http.MethodGet, "/project"},
		{http.MethodGet, "/login"},
		{http.MethodGet, "/login?redir=%2Fproject"},
		{http.MethodGet, "/login?redir=https%3A%2F%2Fevil.example%2Fadmin"},
		{http.MethodPost, "/js/bundle.js"},
	} {
		req := httptest.NewRequest(blocked.method, blocked.target, nil)
		if maintenanceExempt(req, "/auth/callback") {
			t.Fatalf("expected %s %s to be blocked during maintenance", blocked.method, blocked.target)
		}
	}

	jsonAccept := httptest.NewRequest(http.MethodGet, "/project", nil)
	jsonAccept.Header.Set("Accept", "Application/JSON; charset=utf-8")
	if !maintenanceJSON(jsonAccept) {
		t.Fatal("expected Application/JSON Accept header to select JSON maintenance response")
	}

	zeroQ := httptest.NewRequest(http.MethodGet, "/project", nil)
	zeroQ.Header.Set("Accept", "application/json;q=0, text/html;q=1")
	if maintenanceJSON(zeroQ) {
		t.Fatal("expected q=0 application/json not to override text/html")
	}

	fetchJSON := httptest.NewRequest(http.MethodPost, "/project/new", strings.NewReader(`{}`))
	fetchJSON.Header.Set("Accept", "*/*")
	fetchJSON.Header.Set("Content-Type", "application/json; charset=utf-8")
	if !maintenanceJSON(fetchJSON) {
		t.Fatal("expected Content-Type: application/json with Accept: */* to select JSON maintenance response")
	}
}

func TestSiteOpsPostgreSQLWorkflow(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_DATABASE_URL for siteops PostgreSQL test")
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

	svc := New(db)
	defer func() {
		tx, err := db.Begin()
		if err == nil {
			_ = SetEditorOpen(ctx, tx, true)
			_, _ = ClearMessages(ctx, tx)
			_ = tx.Commit()
		}
	}()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := PublishMessage(ctx, tx, "Scheduled maintenance tonight")
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := SetEditorOpen(ctx, tx, false); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	disc, err := RequestDisconnect(ctx, tx, 2*time.Second)
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	msgs, err := svc.Messages(ctx)
	if err != nil || len(msgs) == 0 || msgs[len(msgs)-1].ID != msg.ID {
		t.Fatalf("Messages = %+v err=%v", msgs, err)
	}
	state, err := svc.EditorState(ctx)
	if err != nil || state.Open || state.DisconnectGeneration < disc.Generation {
		t.Fatalf("EditorState = %+v err=%v", state, err)
	}

	commands, err := svc.DisconnectsAfter(ctx, disc.Generation-1)
	if err != nil || len(commands) == 0 {
		t.Fatalf("DisconnectsAfter = %+v err=%v", commands, err)
	}
	last := commands[len(commands)-1]
	if last.Delay != 2*time.Second || last.Remaining <= 0 || last.Remaining > 2*time.Second {
		t.Fatalf("unexpected disconnect timing: %+v", last)
	}

	mux := http.NewServeMux()
	svc.RegisterStatus(mux)
	mux.HandleFunc("GET /project", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /git/0123456789abcdef01234567/info/refs", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("POST /logout", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusSeeOther) })

	guarded := svc.Guard(mux, "/auth/callback", nil)

	statusRec := httptest.NewRecorder()
	guarded.ServeHTTP(statusRec, httptest.NewRequest(http.MethodGet, "/status", nil))
	if statusRec.Code != http.StatusOK || !strings.Contains(statusRec.Body.String(), "closed") {
		t.Fatalf("GET /status = %d %q", statusRec.Code, statusRec.Body.String())
	}

	gitRec := httptest.NewRecorder()
	guarded.ServeHTTP(gitRec, httptest.NewRequest(http.MethodGet, "/git/0123456789abcdef01234567/info/refs", nil))
	if gitRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /git/... during maintenance = %d, want 503", gitRec.Code)
	}

	logoutRec := httptest.NewRecorder()
	guarded.ServeHTTP(logoutRec, httptest.NewRequest(http.MethodPost, "/logout", nil))
	if logoutRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /logout during maintenance = %d, want 303", logoutRec.Code)
	}

	rootRec := httptest.NewRecorder()
	guarded.ServeHTTP(rootRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rootRec.Code != http.StatusOK {
		t.Fatalf("GET / during maintenance = %d, want 200", rootRec.Code)
	}
}
