package main

import (
	"log/slog"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestProductClonesFromOriginalDashboard(t *testing.T) {
	dsn, chrome := os.Getenv("SYNTROFIC_TEX_PRODUCT_TEST_DATABASE_URL"), os.Getenv("SYNTROFIC_TEX_CHROME")
	if dsn == "" || chrome == "" || os.Getenv("SYNTROFIC_TEX_FRONTEND_DIR") == "" {
		t.Skip("set the product database, Chrome and frontend directory")
	}
	ctx := t.Context()
	configureProductTestOIDC(t)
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
	user := createProductTestUser(t, db, "Dashboard copier")
	defer func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, user.id)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id=$1`, user.id)
	}()
	const name = "Dashboard copy fixture"
	src, err := projects.New(db).Create(ctx, user.id, name, "blank")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_tags (id,user_id,name) VALUES ($1,$1,'Local tag')`, user.id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_tag_members (user_id,tag_id,project_id) VALUES ($1,$1,$2)`,
		user.id, src.ID); err != nil {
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
	browser := exec.CommandContext(ctx, "node", filepath.Join(repo, "backend", "frontend", "test-clone.cjs"),
		filepath.Join(repo, "prototypes", "collaboration", "node_modules", "playwright-core"), chrome, server.URL, name)
	browser.Env = append(os.Environ(), "SYNTROFIC_TEX_CLONE_TEST_SESSION="+user.session)
	if output, err := browser.CombinedOutput(); err != nil {
		t.Fatalf("original project copy failed: %v\n%s", err, output)
	}
	var copies int
	if err := db.QueryRowContext(ctx, `
		SELECT count(*) FROM syntrofic_tex.project_tag_members WHERE user_id=$1 AND tag_id=$1 AND project_id<>$2`,
		user.id, src.ID).Scan(&copies); err != nil || copies != 1 {
		t.Fatalf("browser copy did not persist its selected tag: %d, %v", copies, err)
	}
}
