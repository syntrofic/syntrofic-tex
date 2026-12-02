package webpages

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestBuiltProjectListInBrowser(t *testing.T) {
	chrome := os.Getenv("SYNTROFIC_TEX_CHROME")
	if chrome == "" {
		t.Skip("set SYNTROFIC_TEX_CHROME to run the upstream frontend smoke test")
	}

	rootDir, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	frontend := filepath.Join(rootDir, "backend", "frontend")
	user := User{
		ID:        "6a0000000000000000000001",
		Email:     "local@example.test",
		FirstName: "Local",
		LastName:  "Author",
	}
	service, err := New(frontendArtifacts(frontend), func(*http.Request) (User, bool) {
		return user, true
	}, func(*http.Request) string { return "browser-smoke-csrf" })
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	service.Register(mux)
	mux.HandleFunc("POST /api/project", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-CSRF-TOKEN") != "browser-smoke-csrf" {
			http.Error(w, "missing CSRF token", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"totalSize": 1,
			"projects": []any{map[string]any{
				"id": "6a0000000000000000000002", "name": "Local Spectral Methods",
				"owner":       map[string]any{"id": user.ID, "email": user.Email, "firstName": user.FirstName, "lastName": user.LastName},
				"lastUpdated": "2026-11-10T10:00:00Z", "lastUpdatedBy": nil,
				"archived": false, "trashed": false, "accessLevel": "owner", "source": "owner",
			}},
		})
	})
	mux.HandleFunc("GET /system/messages", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
	})

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	command := exec.CommandContext(t.Context(), "node",
		filepath.Join(frontend, "test-project-list.cjs"),
		filepath.Join(rootDir, "prototypes", "collaboration", "node_modules", "playwright-core"),
		chrome, server.URL,
	)
	command.Env = append(os.Environ(), "SYNTROFIC_TEX_BROWSER_TEST_SESSION=")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("browser smoke test: %v\n%s", err, output)
	}
}

func frontendArtifacts(frontend string) string {
	if dir := os.Getenv("SYNTROFIC_TEX_FRONTEND_DIR"); dir != "" {
		return dir
	}
	return filepath.Join(frontend, "dist")
}
