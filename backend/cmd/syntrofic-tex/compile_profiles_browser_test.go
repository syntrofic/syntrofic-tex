package main

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/texprofiles"
)

func TestProductOriginalCompileSettings(t *testing.T) {
	dsn, chrome := os.Getenv("SYNTROFIC_TEX_COMPILE_TEST_DATABASE_URL"), os.Getenv("SYNTROFIC_TEX_CHROME")
	if dsn == "" || chrome == "" || os.Getenv("SYNTROFIC_TEX_FRONTEND_DIR") == "" {
		t.Skip("set the disposable PostgreSQL, Chrome and frontend paths")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	configureProductTestOIDC(t)
	const alternate = "texlive-basic:2026.1"
	t.Setenv("SYNTROFIC_TEX_TEXLIVE_PROFILES", `[{"name":"`+alternate+`","image":"sha256:`+strings.Repeat("a", 64)+`","description":"TeX Live Basic 2026"}]`)
	t.Setenv("SYNTROFIC_TEX_TEXLIVE_DEFAULT", alternate)
	t.Setenv("SYNTROFIC_TEX_PNG2PDF_IMAGE", "sha256:"+strings.Repeat("b", 64))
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
	owner := createProductTestUser(t, db, "Compiler settings project owner")
	defer func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, owner.id)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id=$1`, owner.id)
	}()
	service, err := newProjects(db)
	if err != nil {
		t.Fatal(err)
	}
	project, err := service.Create(ctx, owner.id, "Compiler settings", "blank")
	if err != nil {
		t.Fatal(err)
	}
	initial, err := service.Snapshot(ctx, owner.id, project.ID)
	if err != nil || initial.ImageName != alternate || initial.Png2PDF {
		t.Fatalf("unexpected saved defaults: image %q, PNG optimization %v, error %v", initial.ImageName, initial.Png2PDF, err)
	}
	handler, err := newProduct(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProduct(handler)
	server := httptest.NewServer(handler)
	defer server.Close()
	repo, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	browser := exec.CommandContext(ctx, "node", filepath.Join(repo, "backend", "frontend", "test-compile-settings.cjs"),
		filepath.Join(repo, "prototypes", "collaboration", "node_modules", "playwright-core"), chrome, server.URL, project.ID,
		alternate, texprofiles.DefaultName)
	browser.Env = append(os.Environ(), "SYNTROFIC_TEX_COMPILE_TEST_SESSION="+owner.session)
	if output, err := browser.CombinedOutput(); err != nil {
		t.Fatalf("original compile settings browser workflow: %v\n%s", err, output)
	}
	updated, err := service.Snapshot(ctx, owner.id, project.ID)
	if err != nil || updated.ImageName != texprofiles.DefaultName || !updated.Png2PDF {
		t.Fatalf("original editor settings did not reach the snapshot: image %q, PNG optimization %v, error %v", updated.ImageName, updated.Png2PDF, err)
	}
}
