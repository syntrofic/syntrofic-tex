package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestProductPythonRunner(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_PYTHON_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_PYTHON_TEST_DATABASE_URL with a local Python worker")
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
	if err := compilejobs.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	configureProductTestOIDC(t)
	t.Setenv("SYNTROFIC_TEX_ENABLE_PYTHON", "true")
	handler, err := newProduct(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProduct(handler)
	owner := createProductTestUser(t, db, "Python")
	outsider := createProductTestUser(t, db, "Python outsider")
	defer func() {
		_, _ = db.Exec("DELETE FROM syntrofic_tex.projects WHERE owner_id=$1", owner.id)
		_, _ = db.Exec("DELETE FROM syntrofic_tex.users WHERE id IN ($1,$2)", owner.id, outsider.id)
	}()
	projectService := projects.New(db)
	archive := pythonFixtureArchive(t)
	project, err := projectService.ImportZIP(ctx, owner.id, "Python project.zip", bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatal(err)
	}
	view, err := projectService.OpenProject(ctx, owner.id, project)
	if err != nil {
		t.Fatal(err)
	}
	var scriptID string
	for _, document := range view.RootFolder[0].Docs {
		if document.Name == "main.py" {
			scriptID = document.ID
		}
	}
	if scriptID == "" {
		t.Fatal("script was not recognized as an editable Python document")
	}

	api := "/project/" + project + "/python"
	send := func(user productTestUser, method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		req.AddCookie(&http.Cookie{Name: "syntrofic_tex_session", Value: user.session})
		req.Header.Set("X-CSRF-Token", user.csrf)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != status {
			t.Fatalf("%s %s: HTTP %d, expected %d: %s", method, path, response.Code, status, response.Body)
		}
		return response
	}
	payload := fmt.Sprintf(`{"documentId":%q}`, scriptID)
	send(productTestUser{}, http.MethodPost, api, payload, http.StatusUnauthorized)
	send(outsider, http.MethodPost, api, payload, http.StatusForbidden)
	submitted := send(owner, http.MethodPost, api, payload, http.StatusAccepted)
	var run struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(submitted.Body.Bytes(), &run); err != nil || run.ID == "" {
		t.Fatalf("Python submission omitted its id: %v", err)
	}
	runURL := api + "/" + run.ID
	send(outsider, http.MethodGet, runURL+"/events", "", http.StatusNotFound)
	server := httptest.NewServer(handler)
	defer server.Close()
	response := requestPythonEvents(ctx, t, server, owner, runURL)
	defer response.Body.Close()
	decoder := json.NewDecoder(response.Body)
	var streamed, sawStderr bool
	for {
		var event struct {
			Type   string `json:"type"`
			Status string `json:"status"`
			Stream string `json:"stream"`
			Line   string `json:"line"`
		}
		if err := decoder.Decode(&event); err != nil {
			t.Fatalf("missing Python terminal result: %v", err)
		}
		if event.Type == "result" {
			if event.Status != "success" || !streamed || !sawStderr {
				t.Fatalf("Python run incomplete: status=%s stdout=%v stderr=%v", event.Status, streamed, sawStderr)
			}
			break
		}
		streamed = streamed || (event.Stream == "stdout" && event.Line == "正在运行 Python")
		sawStderr = sawStderr || (event.Stream == "stderr" && event.Line == "Python stderr fixture")
	}
	send(outsider, http.MethodGet, runURL+"/files/0", "", http.StatusNotFound)
	output := send(owner, http.MethodGet, runURL+"/files/0", "", http.StatusOK)
	if output.Body.String() != "42" {
		t.Fatalf("generated Python file contained %q", output.Body.String())
	}

	chrome := os.Getenv("SYNTROFIC_TEX_CHROME")
	if chrome == "" || os.Getenv("SYNTROFIC_TEX_FRONTEND_DIR") == "" {
		return
	}
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	browser := exec.CommandContext(ctx, "node",
		filepath.Join(root, "backend", "frontend", "test-python.cjs"),
		filepath.Join(root, "prototypes", "collaboration", "node_modules", "playwright-core"),
		chrome, server.URL, project)
	browser.Env = append(os.Environ(), "SYNTROFIC_TEX_PYTHON_BROWSER_SESSION="+owner.session)
	if output, err := browser.CombinedOutput(); err != nil {
		t.Fatalf("original Python runner failed in Chrome: %v\n%s", err, output)
	}
}

func requestPythonEvents(ctx context.Context, t *testing.T, server *httptest.Server, user productTestUser, runURL string) *http.Response {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+runURL+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.AddCookie(&http.Cookie{Name: "syntrofic_tex_session", Value: user.session})
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "application/x-ndjson" {
		response.Body.Close()
		t.Fatalf("unexpected Python stream response: HTTP %d", response.StatusCode)
	}
	return response
}

func pythonFixtureArchive(t *testing.T) []byte {
	t.Helper()
	var output bytes.Buffer
	archive := zip.NewWriter(&output)
	for path, contents := range map[string]string{
		"main.tex":  "\\documentclass{article}\n\\begin{document}\nPython runner fixture\n\\end{document}\n",
		"helper.py": "VALUE = 20\n",
		"main.py": `import helper
import sys
import time
from pathlib import Path
print("正在运行 Python")
print("Python stderr fixture", file=sys.stderr)
time.sleep(1.2)
Path("generated").mkdir(exist_ok=True)
Path("generated/result.txt").write_text(str(helper.VALUE + 22))
helper.VALUE + 22
`,
		"sleep.py": `import time
from pathlib import Path
print("waiting to be stopped")
time.sleep(20)
Path("unexpected.txt").write_text("should not be saved")
`,
	} {
		file, err := archive.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write([]byte(contents)); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}
