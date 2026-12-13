package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestReadFeatureUpdateAllFlagsAndValidation(t *testing.T) {
	raw := map[string]json.RawMessage{
		"compileTimeout": json.RawMessage(`120`),
		"collaborators":  json.RawMessage(`5`),
		"versioning":     json.RawMessage(`false`),
		"trackChanges":   json.RawMessage(`false`),
		"symbolPalette":  json.RawMessage(`false`),
		"gitBridge":      json.RawMessage(`false`),
		"dropbox":        json.RawMessage(`false`),
		"github":         json.RawMessage(`false`),
		"gitlab":         json.RawMessage(`false`),
		"gitea":          json.RawMessage(`false`),
		"zotero":         json.RawMessage(`false`),
		"mendeley":       json.RawMessage(`false`),
	}
	got, err := readFeatureUpdate(raw)
	if err != nil || got.Count() != 12 || *got.Collaborators != 5 || *got.CompileTimeout != 120 {
		t.Fatalf("readFeatureUpdate valid failed: %+v err=%v", got, err)
	}
	if _, err := readFeatureUpdate(map[string]json.RawMessage{"collaborators": json.RawMessage(`-1`)}); err != nil {
		t.Fatalf("expected collaborators=-1 to succeed, got %v", err)
	}
	for _, invalid := range []map[string]json.RawMessage{
		{"collaborators": json.RawMessage(`0`)},
		{"collaborators": json.RawMessage(`-2`)},
		{"collaborators": json.RawMessage(`10001`)},
		{"collaborators": json.RawMessage(`3000000000`)},
		{"compileTimeout": json.RawMessage(`601`)},
		{"unknownFlag": json.RawMessage(`true`)},
	} {
		if _, err := readFeatureUpdate(invalid); err == nil {
			t.Fatalf("expected invalid feature update %v to fail", invalid)
		}
	}
}

func TestParseUserUpdateSuspensionAndSelfGuard(t *testing.T) {
	parsed, err := parseUserUpdate(map[string]json.RawMessage{
		"suspended": json.RawMessage(`true`),
		"features":  json.RawMessage(`{"dropbox":false}`),
	})
	if err != nil || parsed.suspended == nil || !*parsed.suspended || parsed.features.Dropbox == nil || *parsed.features.Dropbox {
		t.Fatalf("parseUserUpdate valid suspension failed: %+v err=%v", parsed, err)
	}
	if _, err := parseUserUpdate(map[string]json.RawMessage{"suspended": json.RawMessage(`"yes"`)}); !errors.Is(err, errBadRequest) {
		t.Fatalf("expected errBadRequest for non-bool suspended, got %v", err)
	}

	svc := &Service{ids: map[string]bool{"0123456789abcdef01234567": true}}
	flag := true
	if _, err := svc.updateUserFeatures(context.Background(), auth.User{ID: "0123456789abcdef01234567"}, "0123456789abcdef01234567", parsed.features, nil, &flag); !errors.Is(err, errBadRequest) {
		t.Fatalf("expected errBadRequest for self-suspension, got %v", err)
	}
}

func TestAllowOpenAnyProjectRouteGating(t *testing.T) {
	restricted := &Service{ids: map[string]bool{"0123456789abcdef01234567": true}}
	if restricted.AllowOpenAnyProject() {
		t.Fatal("expected AllowOpenAnyProject false by default")
	}
	if _, err := restricted.transferProjectOwnershipHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", nil), auth.User{ID: "0123456789abcdef01234567"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound when AllowOpenAnyProject is false, got %v", err)
	}
}

func TestAdminSuspendAndTransferProjectsPostgreSQL(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_TEST_ADMIN_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_ADMIN_DATABASE_URL or SYNTROFIC_TEX_TEST_DATABASE_URL to a disposable PostgreSQL database")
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

	actorID, departingID, recipientID := fixtureID(), fixtureID(), fixtureID()
	for i, u := range []struct{ id, email string }{
		{actorID, "admin-" + actorID + "@example.test"},
		{departingID, "depart-" + departingID + "@example.test"},
		{recipientID, "keep-" + recipientID + "@example.test"},
	} {
		_ = i
		if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users (id, issuer, subject, email) VALUES ($1, 'http://localhost', $1, $2)`, u.id, u.email); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM syntrofic_tex.users WHERE id IN ($1, $2, $3)`, actorID, departingID, recipientID)
	}()

	createTestSession(t, db, departingID)
	// Seed git_access_tokens, remote_git_credentials, and reference_accounts to verify revocation on feature disable & suspend.
	var tokenHash [32]byte
	tokenHash[0] = 1
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.git_access_tokens (id, user_id, token_hash, token_partial) VALUES ($1, $2, $3, 'olp_abcd')`, fixtureID(), departingID, tokenHash[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.remote_git_credentials (provider, user_id, sealed) VALUES ('github', $1, $2)`, departingID, make([]byte, 32)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.reference_accounts (user_id, provider, credentials) VALUES ($1, 'zotero', $2)`, departingID, []byte("enc")); err != nil {
		t.Fatal(err)
	}
	store := projects.New(db)
	proj, err := store.Create(ctx, departingID, "Handover Paper", "blank")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM syntrofic_tex.projects WHERE id = $1`, proj.ID)
	}()

	svc, err := New(db, Config{IDs: actorID, Projects: store, AllowOpenAnyProject: true})
	if err != nil {
		t.Fatal(err)
	}
	actor := auth.User{ID: actorID, Email: "admin@example.test"}
	flag := true
	res, err := svc.updateUserFeatures(ctx, actor, departingID, parsedUserUpdate{}.features, nil, &flag)
	if err != nil {
		t.Fatalf("suspend user failed: %v", err)
	}
	if res.(map[string]any)["suspended"] != true {
		t.Fatalf("unexpected suspend response: %+v", res)
	}
	var sessionCount int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM syntrofic_tex.sessions WHERE user_id=$1`, departingID).Scan(&sessionCount); err != nil || sessionCount != 0 {
		t.Fatalf("expected sessions revoked on suspend, count=%d err=%v", sessionCount, err)
	}
	var remainingCreds int
	if err := db.QueryRowContext(ctx, `
		SELECT (SELECT count(*) FROM syntrofic_tex.git_access_tokens WHERE user_id=$1) +
		       (SELECT count(*) FROM syntrofic_tex.remote_git_credentials WHERE user_id=$1) +
		       (SELECT count(*) FROM syntrofic_tex.reference_accounts WHERE user_id=$1)`, departingID).Scan(&remainingCreds); err != nil || remainingCreds != 0 {
		t.Fatalf("expected third-party & git credentials revoked on suspend, remaining=%d err=%v", remainingCreds, err)
	}
	var suspendedDB bool
	if err := db.QueryRowContext(ctx, `SELECT suspended FROM syntrofic_tex.users WHERE id=$1`, departingID).Scan(&suspendedDB); err != nil || !suspendedDB {
		t.Fatalf("expected users.suspended=true, got %v err=%v", suspendedDB, err)
	}

	transferred, err := store.AdminTransferAllProjects(ctx, departingID, recipientID, func(tx *sql.Tx, projectIDs []string) error {
		return auditAction(ctx, tx, actor, "user", departingID, "transfer-projects", map[string]any{
			"toUserId": recipientID, "projectCount": len(projectIDs),
		})
	})
	if err != nil || transferred != 1 {
		t.Fatalf("AdminTransferAllProjects = (%d, %v), want (1, nil)", transferred, err)
	}
	view, err := store.OpenProject(ctx, recipientID, proj.ID)
	if err != nil || view.Owner.ID != recipientID {
		t.Fatalf("transferred project owner = %+v err=%v", view.Owner, err)
	}
	var auditCount int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM syntrofic_tex.admin_audit_entries WHERE target_id=$1 AND operation IN ('suspend-user','transfer-projects')`, departingID).Scan(&auditCount); err != nil || auditCount != 2 {
		t.Fatalf("expected 2 audit entries for suspend & transfer, got %d err=%v", auditCount, err)
	}
}
