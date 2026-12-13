package iam

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"os"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

func TestOverridesCountAllTwelveFields(t *testing.T) {
	vInt := 120
	vBool := false
	o := FeatureOverrides{
		CompileTimeout: &vInt,
		Collaborators:  &vInt,
		Versioning:     &vBool,
		TrackChanges:   &vBool,
		SymbolPalette:  &vBool,
		GitBridge:      &vBool,
		Dropbox:        &vBool,
		GitHub:         &vBool,
		GitLab:         &vBool,
		Gitea:          &vBool,
		Zotero:         &vBool,
		Mendeley:       &vBool,
	}
	if got := o.Count(); got != 12 {
		t.Fatalf("Overrides.Count() = %d, want 12", got)
	}
	if got := (FeatureOverrides{}).Count(); got != 0 {
		t.Fatalf("empty Overrides.Count() = %d, want 0", got)
	}
}

func TestForUserForProjectUpdateAndImportPostgreSQL(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_DATABASE_URL for accountfeatures PostgreSQL test")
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

	randID := func() string {
		var b [12]byte
		_, _ = rand.Read(b[:])
		return hex.EncodeToString(b[:])
	}
	userID := randID()
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users (id, issuer, subject) VALUES ($1, 'feat-test', $1)`, userID); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM syntrofic_tex.users WHERE id = $1`, userID)
	}()

	// Default when no override row exists and defaultCompileTimeout <= 0.
	def, err := FeaturesForUser(ctx, db, userID, 0)
	if err != nil || def.CompileTimeout != DefaultCompileTimeout || def.Collaborators != -1 || !def.Versioning || !def.GitBridge {
		t.Fatalf("unexpected default effective features: %+v err=%v", def, err)
	}

	// Update overrides.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	timeout240, collab3, f := 240, 3, false
	if err := UpdateFeatureOverrides(ctx, tx, userID, FeatureOverrides{CompileTimeout: &timeout240, Collaborators: &collab3, Dropbox: &f}); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	// Import must not overwrite already-set DB overrides, only fill NULL columns.
	timeout90, tFlag := 90, false
	if err := ImportFeatureOverrides(ctx, tx, userID, FeatureOverrides{}); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := ImportFeatureOverrides(ctx, tx, userID, FeatureOverrides{CompileTimeout: &timeout90, Versioning: &tFlag}); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	eff, err := FeaturesForUser(ctx, db, userID, 180)
	if err != nil {
		t.Fatal(err)
	}
	if eff.CompileTimeout != 240 || eff.Collaborators != 3 || eff.Dropbox || eff.Versioning {
		t.Fatalf("unexpected effective user features after Update+Import: %+v", eff)
	}
}
