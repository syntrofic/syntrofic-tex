package main

import (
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

func TestProductVisualParity(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_VISUAL_DATABASE_URL")
	chrome := os.Getenv("SYNTROFIC_TEX_CHROME")
	referencePath := os.Getenv("SYNTROFIC_TEX_VISUAL_REFERENCE")
	if dsn == "" || chrome == "" || referencePath == "" || os.Getenv("SYNTROFIC_TEX_FRONTEND_DIR") == "" {
		t.Skip("set the visual parity fixture and frontend environment variables documented in backend/frontend/README.md")
	}
	data, err := os.ReadFile(referencePath)
	if err != nil {
		t.Fatal(err)
	}
	var reference struct {
		Name         string    `json:"projectName"`
		Email        string    `json:"email"`
		LastModified time.Time `json:"lastUpdated"`
	}
	if err := json.Unmarshal(data, &reference); err != nil {
		t.Fatal(err)
	}
	if reference.Name == "" || reference.Email == "" || reference.LastModified.IsZero() {
		t.Fatal("the upstream reference fixture must include the project name, owner email and project modification time")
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
	configureProductTestOIDC(t)
	handler, err := newProduct(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProduct(handler)
	owner := createProductTestUser(t, db, "TeX")
	defer db.Exec("DELETE FROM syntrofic_tex.users WHERE id = $1", owner.id)
	if _, err := db.ExecContext(ctx, `UPDATE syntrofic_tex.users
		SET email = $2, last_name = 'Local' WHERE id = $1`, owner.id, reference.Email); err != nil {
		t.Fatal(err)
	}
	service := projects.New(db)
	project, err := service.Create(ctx, owner.id, reference.Name, "none")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Exec("DELETE FROM syntrofic_tex.projects WHERE id = $1", project.ID)
	if err := service.WriteTextAtPath(ctx, owner.id, project.ID, "sections/intro.tex", true, false,
		func(string) (string, error) { return "", nil }, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE syntrofic_tex.projects
		SET last_updated = $2 WHERE id = $1`, project.ID, reference.LastModified); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	repo, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	outputDir := os.Getenv("SYNTROFIC_TEX_VISUAL_OUTPUT")
	if outputDir == "" {
		outputDir = t.TempDir()
	}
	command := exec.CommandContext(ctx, "node",
		filepath.Join(repo, "backend", "frontend", "test-visual-parity.cjs"),
		filepath.Join(repo, "prototypes", "collaboration", "node_modules", "playwright-core"),
		chrome, server.URL, project.ID, referencePath, outputDir)
	command.Env = append(os.Environ(), "SYNTROFIC_TEX_VISUAL_SESSION="+owner.session)
	output, err := command.CombinedOutput()
	t.Log(string(output))
	if err != nil {
		t.Fatalf("visual parity matrix failed: %v", err)
	}
}
