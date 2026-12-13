package main

import (
	"context"
	"encoding/json"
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

func TestProductProjectTrashAndDownloadInOriginalBrowser(t *testing.T) {
	dsn, chrome := os.Getenv("SYNTROFIC_TEX_TEST_TRASH_BROWSER_DATABASE_URL"), os.Getenv("SYNTROFIC_TEX_CHROME")
	if dsn == "" || chrome == "" || os.Getenv("SYNTROFIC_TEX_FRONTEND_DIR") == "" {
		t.Skip("set the local trash browser database, Chrome and frontend artifacts")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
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
	owner := createProductTestUser(t, db, "Trash browser owner")
	member := createProductTestUser(t, db, "Trash browser collaborator")
	defer func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, owner.id)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id IN ($1,$2)`, owner.id, member.id)
	}()
	service := projects.New(db)
	fixture := map[string]string{}
	for _, name := range []string{"Browser trash draft", "Browser shared draft"} {
		project, err := service.Create(ctx, owner.id, name, "blank")
		if err != nil {
			t.Fatal(err)
		}
		fixture[name] = project.ID
		if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_members (project_id,user_id,role)
			VALUES ($1,$2,'review')`, project.ID, member.id); err != nil {
			t.Fatal(err)
		}
	}
	encoded, err := json.Marshal(fixture)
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
	command := exec.CommandContext(ctx, "node", filepath.Join(repo, "backend", "frontend", "test-trash.cjs"),
		filepath.Join(repo, "prototypes", "collaboration", "node_modules", "playwright-core"), chrome, server.URL, string(encoded))
	command.Env = append(os.Environ(), "SYNTROFIC_TEX_TRASH_TEST_OWNER_SESSION="+owner.session, "SYNTROFIC_TEX_TRASH_TEST_MEMBER_SESSION="+member.session)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("original project trash browser test: %v\n%s", err, output)
	}
}
