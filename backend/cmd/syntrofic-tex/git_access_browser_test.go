package main

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestProductGitAccessInOriginalBrowser(t *testing.T) {
	dsn, chrome := os.Getenv("SYNTROFIC_TEX_TEST_GIT_ACCESS_BROWSER_DATABASE_URL"), os.Getenv("SYNTROFIC_TEX_CHROME")
	if dsn == "" || chrome == "" || os.Getenv("SYNTROFIC_TEX_FRONTEND_DIR") == "" {
		t.Skip("set the local Git access browser database, Chrome and frontend artifacts")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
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
	owner := createProductTestUser(t, db, "Git token creator")
	defer func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, owner.id)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id=$1`, owner.id)
	}()
	project, err := projects.New(db).Create(ctx, owner.id, "Personal Git project", "blank")
	if err != nil {
		t.Fatal(err)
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
	browser := exec.CommandContext(ctx, "node", filepath.Join(repo, "backend", "frontend", "test-git-access.cjs"),
		filepath.Join(repo, "prototypes", "collaboration", "node_modules", "playwright-core"), chrome, server.URL, project.ID)
	browser.Env = append(os.Environ(), "SYNTROFIC_TEX_GIT_ACCESS_TEST_SESSION="+owner.session)
	if output, err := browser.CombinedOutput(); err != nil {
		t.Fatalf("original Git access token browser test: %v\n%s", err, output)
	}
}
