package postgres

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"os"
	"slices"
	"testing"
)

func TestExtractSnapshotImageIDs(t *testing.T) {
	const (
		imgA = "12345678-1234-4abc-8abc-123456789abc"
		imgB = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	err := json.NewEncoder(gz).Encode(map[string]any{
		"Files": []map[string]any{
			{"Path": "main.tex", "Kind": "doc"},
			{"Path": "fig1.png", "Kind": "file", "image": map[string]any{"object_id": imgA}},
			{"Path": "fig1-copy.png", "Kind": "file", "image": map[string]any{"object_id": imgA}},
			{"Path": "builtin.png", "Kind": "file", "image": map[string]any{"builtin": "sample.png"}},
			{"Path": "bad.png", "Kind": "file", "image": map[string]any{"object_id": "not-a-uuid"}},
			{"Path": "fig2.jpg", "Kind": "file", "image": map[string]any{"object_id": imgB}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := extractSnapshotImageIDs(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{imgA, imgB}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestMigrateRecordAuditAndSuspendedMembership(t *testing.T) {
	if _, err := Open("://bad-url"); err == nil {
		t.Fatal("expected invalid database URL to fail")
	}
	if err := RecordAudit(context.Background(), nil, "user", "0123456789abcdef01234567", "noop", "", "", "", nil); err != nil {
		t.Fatalf("nil db RecordAudit = %v", err)
	}

	dsn := os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_DATABASE_URL for PostgreSQL migration test")
	}
	ctx := t.Context()
	db, err := Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if err := Migrate(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	// Verify idempotent second run.
	if err := Migrate(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}

	randID := func() string {
		var b [12]byte
		_, _ = rand.Read(b[:])
		return hex.EncodeToString(b[:])
	}
	userID, projID := randID(), randID()
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users (id, issuer, subject) VALUES ($1, 'pg-test', $1)`, userID); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM syntrofic_tex.admin_audit_entries WHERE target_id = $1`, userID)
		_, _ = db.ExecContext(context.Background(), `DELETE FROM syntrofic_tex.projects WHERE id = $1`, projID)
		_, _ = db.ExecContext(context.Background(), `DELETE FROM syntrofic_tex.users WHERE id = $1`, userID)
	}()

	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.projects (id, owner_id, name) VALUES ($1, $2, 'Membership Test')`, projID, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_members (project_id, user_id, role) VALUES ($1, $2, 'owner')`, projID, userID); err != nil {
		t.Fatal(err)
	}

	var active bool
	if err := db.QueryRowContext(ctx, `SELECT syntrofic_tex.project_membership_active($1, $2)`, projID, userID).Scan(&active); err != nil || !active {
		t.Fatalf("expected active membership before suspension: active=%v err=%v", active, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE syntrofic_tex.users SET suspended = true WHERE id = $1`, userID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT syntrofic_tex.project_membership_active($1, $2)`, projID, userID).Scan(&active); err != nil || active {
		t.Fatalf("expected suspended user membership to be inactive: active=%v err=%v", active, err)
	}

	if err := RecordAudit(ctx, db, "user", userID, "suspend-user", userID, "admin@example.test", "127.0.0.1", map[string]bool{"suspended": true}); err != nil {
		t.Fatalf("RecordAudit failed: %v", err)
	}
}
