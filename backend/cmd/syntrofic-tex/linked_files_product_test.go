package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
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
	"github.com/syntrofic/syntrofic-tex/backend/internal/remotefiles"
)

func TestProductLinkedSources(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_LINKED_FILES_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set a dedicated local PostgreSQL database for linked files")
	}
	ctx := t.Context()
	configureProductTestOIDC(t)
	if artifacts := os.Getenv("SYNTROFIC_TEX_LINKED_FILES_TEST_FRONTEND_DIR"); artifacts != "" {
		t.Setenv("SYNTROFIC_TEX_FRONTEND_DIR", artifacts)
	} else {
		t.Setenv("SYNTROFIC_TEX_FRONTEND_DIR", "")
	}
	t.Setenv("SYNTROFIC_TEX_LINKED_FILE_TYPES", "url,project_file,project_output_file")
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
	owner, editor := createProductTestUser(t, db, "Linked sources owner"), createProductTestUser(t, db, "Linked sources editor")
	defer func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, owner.id)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id IN ($1,$2)`, owner.id, editor.id)
	}()
	store := projects.New(db)
	createProject := func(name string) projects.ProjectView {
		t.Helper()
		result, err := store.Create(ctx, owner.id, name, "blank")
		if err != nil {
			t.Fatal(err)
		}
		view, err := store.OpenProject(ctx, owner.id, result.ID)
		if err != nil {
			t.Fatal(err)
		}
		return view
	}
	target, source := createProject("Linked file destination"), createProject("Linked file source")
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_members(project_id,user_id,role) VALUES($1,$2,'readAndWrite')`, target.ID, editor.id); err != nil {
		t.Fatal(err)
	}
	fileBody := "first URL contents"
	app, err := newProductWithClients(ctx, db, productIntegrationClients{linkedFileFetch: func(_ context.Context, url string, limit int64) ([]byte, error) {
		if url != "http://fixture.example/linked.csv" || limit != projects.MaxArchiveBytes {
			return nil, remotefiles.ErrAddress
		}
		return []byte(fileBody), nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeProduct(app)
	worker, err := compilejobs.New(db, store)
	if err != nil {
		t.Fatal(err)
	}
	workerCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- worker.RunWorker(workerCtx, guestFixtureCompiler{}, 1) }()
	defer func() {
		stop()
		if err := <-done; err != nil {
			t.Errorf("stop fixture worker: %v", err)
		}
	}()

	request := func(actor productTestUser, method, path string, input any, status int) []byte {
		t.Helper()
		var reader io.Reader
		if input != nil {
			payload, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			reader = bytes.NewReader(payload)
		}
		r := httptest.NewRequest(method, path, reader)
		r.AddCookie(&http.Cookie{Name: "syntrofic_tex_session", Value: actor.session})
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-CSRF-Token", actor.csrf)
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s returned %d, expected %d: %s", method, path, w.Code, status, w.Body.String())
		}
		return w.Body.Bytes()
	}
	targetURL := "/project/" + target.ID
	create := func(actor productTestUser, provider, name string, data any, status int) string {
		payload := request(actor, http.MethodPost, targetURL+"/linked_file", map[string]any{
			"provider": provider, "name": name, "parent_folder_id": target.RootFolder[0].ID, "data": data,
		}, status)
		var result struct {
			ID string `json:"new_file_id"`
		}
		if status == http.StatusOK && (json.Unmarshal(payload, &result) != nil || result.ID == "") {
			t.Fatalf("linked creation did not return an ID: %s", payload)
		}
		return result.ID
	}
	refresh := func(actor productTestUser, id string) string {
		t.Helper()
		payload := request(actor, http.MethodPost, targetURL+"/linked_file/"+id+"/refresh", map[string]any{}, http.StatusOK)
		var result struct {
			ID string `json:"new_file_id"`
		}
		if err := json.Unmarshal(payload, &result); err != nil || result.ID == "" || result.ID == id {
			t.Fatalf("refresh did not return a replacement: %s", payload)
		}
		return result.ID
	}
	read := func(id string) string {
		return string(request(owner, http.MethodGet, targetURL+"/file/"+id, nil, http.StatusOK))
	}
	urlFile := create(owner, "url", "linked.csv", map[string]string{"url": "fixture.example/linked.csv"}, http.StatusOK)
	if read(urlFile) != fileBody {
		t.Fatal("URL link did not persist its source bytes")
	}
	fileBody = "URL refreshed by another project editor"
	if read(refresh(editor, urlFile)) != fileBody {
		t.Fatal("URL refresh did not update the file")
	}
	data := map[string]string{"source_project_id": source.ID, "source_entity_path": "/main.tex"}
	create(editor, "project_file", "source.tex", data, http.StatusForbidden)
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_members(project_id,user_id,role) VALUES($1,$2,'readOnly')`, source.ID, editor.id); err != nil {
		t.Fatal(err)
	}
	projectFile := create(editor, "project_file", "source.tex", data, http.StatusOK)
	if !strings.Contains(read(projectFile), `\documentclass`) {
		t.Fatal("linked project document was not copied")
	}
	if _, err := db.ExecContext(ctx, `UPDATE syntrofic_tex.project_entries SET body='Refreshed source',version=version+1 WHERE id=$1`, *source.RootDocID); err != nil {
		t.Fatal(err)
	}
	if read(refresh(editor, projectFile)) != "Refreshed source" {
		t.Fatal("linked project refresh did not read the latest source")
	}
	var build struct {
		ID string `json:"buildId"`
	}
	if err := json.Unmarshal(request(editor, http.MethodPost, "/project/"+source.ID+"/compile", map[string]any{}, http.StatusOK), &build); err != nil || build.ID == "" {
		t.Fatalf("source compile did not return a build: %+v %v", build, err)
	}
	output := create(editor, "project_output_file", "linked.pdf", map[string]string{
		"source_project_id": source.ID, "source_output_file_path": "output.pdf", "build_id": build.ID,
	}, http.StatusOK)
	if !strings.HasPrefix(read(refresh(editor, output)), "%PDF-") {
		t.Fatal("linked PDF refresh did not compile the source project")
	}
	if _, err := db.ExecContext(ctx, `UPDATE syntrofic_tex.linked_file_limits SET used=100 WHERE project_id=$1 AND action='create'`, target.ID); err != nil {
		t.Fatal(err)
	}
	create(owner, "url", "limited.csv", map[string]string{"url": "fixture.example/linked.csv"}, http.StatusTooManyRequests)
	chrome := os.Getenv("SYNTROFIC_TEX_CHROME")
	if chrome == "" || os.Getenv("SYNTROFIC_TEX_FRONTEND_DIR") == "" {
		return
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM syntrofic_tex.linked_file_limits WHERE project_id=$1`, target.ID); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(app)
	defer server.Close()
	repo, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(ctx, "node", filepath.Join(repo, "backend", "frontend", "test-linked-files.cjs"),
		filepath.Join(repo, "prototypes", "collaboration", "node_modules", "playwright-core"), chrome,
		server.URL, target.ID, source.ID)
	command.Env = append(os.Environ(), "SYNTROFIC_TEX_LINKED_BROWSER_SESSION="+owner.session)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("original linked file dialog: %v\n%s", err, output)
	}
}
