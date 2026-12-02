package webpages

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestBuiltEditorInBrowser(t *testing.T) {
	chrome := os.Getenv("SYNTROFIC_TEX_CHROME")
	if chrome == "" {
		t.Skip("set SYNTROFIC_TEX_CHROME to run the upstream editor smoke test")
	}
	rootDir, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	frontend := filepath.Join(rootDir, "backend", "frontend")
	owner := User{
		ID:        "6a0000000000000000000001",
		Email:     "local@example.test",
		FirstName: "Local",
		LastName:  "Author",
	}
	docID := "6a0000000000000000000003"
	project := projects.ProjectView{
		ID: "6a0000000000000000000002", Name: `Local "Spectral" & Methods`,
		Compiler: "pdflatex", PrivilegeLevel: "owner", PublicAccessLevel: "private",
		RootDocID: &docID, SpellCheckLanguage: "", ReferenceFormat: "bibtex",
		RootFolder: []projects.Folder{{
			ID: "6a0000000000000000000004", Name: "rootFolder",
			Docs:    []projects.Document{{ID: docID, Name: "main.tex"}},
			Files:   []projects.File{},
			Folders: []projects.Folder{},
		}},
		Owner: projects.EditorUser{
			ID: owner.ID, Email: owner.Email, FirstName: owner.FirstName,
			LastName: owner.LastName, Privileges: "owner",
		},
		Members: []projects.EditorUser{}, Invites: []projects.ProjectInvite{},
		Features: projects.ProjectFeatures{CompileTimeout: 60, CompileGroup: "standard", Collaborators: -1},
	}
	service, err := New(frontendArtifacts(frontend), func(r *http.Request) (User, bool) {
		_, err := r.Cookie("local-editor-author")
		return owner, err == nil
	}, func(*http.Request) string { return "editor-browser-smoke-csrf" })
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	service.Register(mux)
	if err := service.RegisterEditor(mux, func(_ context.Context, userID, projectID string) (projects.ProjectView, error) {
		if projectID != project.ID {
			return projects.ProjectView{}, projects.ErrNotFound
		}
		if userID != owner.ID {
			return projects.ProjectView{}, projects.ErrForbidden
		}
		return project, nil
	}, nil); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	payload, err := json.Marshal(project)
	if err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(t.Context(), "node",
		filepath.Join(frontend, "test-editor.cjs"),
		filepath.Join(rootDir, "prototypes", "collaboration", "node_modules", "playwright-core"),
		chrome, server.URL, string(payload),
	)
	command.Env = append(os.Environ(), "SYNTROFIC_TEX_BROWSER_TEST_SESSION=")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("upstream editor browser test: %v\n%s", err, output)
	}
}
