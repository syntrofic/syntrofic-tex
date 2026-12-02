package templates

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestGalleryPublicationAndCopy(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_TEST_TEMPLATES_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_TEMPLATES_DATABASE_URL for the disposable PostgreSQL gallery test")
	}
	ctx := t.Context()
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := postgres.Migrate(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	manager, reader, outsider := randomID(), randomID(), randomID()
	name := "Publication " + randomID()
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.templates WHERE owner_id=$1`, manager)
		for _, userID := range []string{manager, reader, outsider} {
			_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, userID)
			_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id=$1`, userID)
		}
	})
	for _, userID := range []string{manager, reader, outsider} {
		if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users (id,issuer,subject) VALUES ($1,'http://localhost',$1)`, userID); err != nil {
			t.Fatal(err)
		}
	}
	memoryImages := &previewFixture{objects: map[string][]byte{}}
	imageServer := httptest.NewServer(memoryImages)
	defer imageServer.Close()
	store, err := projects.NewImageStore(imageServer.URL, "test-app", "local-test-password")
	if err != nil {
		t.Fatal(err)
	}
	projectService := projects.NewWithImageStore(db, store)
	project, err := projectService.Create(ctx, manager, "Test source", "example")
	if err != nil {
		t.Fatal(err)
	}
	thirdParty, err := projectService.Create(ctx, outsider, "Another private project", "blank")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE syntrofic_tex.projects SET compiler='lualatex',spell_check_language='de_DE' WHERE id=$1`, project.ID); err != nil {
		t.Fatal(err)
	}
	snapshot, err := projectService.SnapshotForCompile(ctx, manager, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Folders = append(snapshot.Folders, "unused")
	text, description, category := "An [author](https://example.org)", "**A template** <script>bad()</script>", "/templates/journals"
	pdf := []byte("%PDF-publication fixture")
	var preview bytes.Buffer
	if err := jpeg.Encode(&preview, image.NewGray(image.Rect(0, 0, 3, 2)), nil); err != nil {
		t.Fatal(err)
	}
	build := func(_ context.Context, userID, projectID, buildID string) (projects.Snapshot, []byte, error) {
		if userID != manager || projectID != project.ID || buildID != "first-build" {
			return projects.Snapshot{}, nil, projects.ErrNotFound
		}
		return snapshot, pdf, nil
	}
	render := func(_ context.Context, userID, projectID, buildID string) ([]byte, []byte, error) {
		if userID != manager || projectID != project.ID || buildID != "first-build" {
			return nil, nil, projects.ErrNotFound
		}
		return preview.Bytes(), preview.Bytes(), nil
	}
	service, err := New(db, projectService, build, render, manager, "journals")
	if err != nil {
		t.Fatal(err)
	}
	form := publishForm{Form: Form{Name: &name, Author: &text, Desc: &description, Category: &category}, Build: "first-build"}
	if _, err := service.publish(ctx, reader, project.ID, form); !errors.Is(err, projects.ErrForbidden) {
		t.Fatalf("ordinary user publishing: %v", err)
	}
	if _, err := service.publish(ctx, manager, thirdParty.ID, form); !errors.Is(err, projects.ErrNotFound) && !errors.Is(err, projects.ErrForbidden) {
		t.Fatalf("manager publishing a private project: %v", err)
	}
	if _, err := service.publish(ctx, manager, project.ID, publishForm{Form: form.Form}); !errors.Is(err, errNoBuild) {
		t.Fatalf("missing build: %v", err)
	}
	id, err := service.publish(ctx, manager, project.ID, form)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.publish(ctx, manager, project.ID, form); !errors.Is(err, errConflict) {
		t.Fatalf("unexpected publish conflict: %v", err)
	}
	detail, err := service.Detail(ctx, "", "_id", id)
	if err != nil || detail.ProjectID != nil || detail.Version != "1" || detail.Language != "de_DE" ||
		detail.Compiler != "lualatex" || !strings.Contains(detail.Author, `<a href="https://example.org">`) ||
		strings.Contains(detail.Description, "<script>") || !strings.Contains(detail.Description, "<strong>A template</strong>") {
		t.Fatalf("public detail %+v, %v", detail, err)
	}
	managerDetails, err := service.Detail(ctx, manager, "name", name)
	if err != nil || managerDetails.ProjectID == nil || *managerDetails.ProjectID != project.ID {
		t.Fatalf("manager detail %+v, %v", managerDetails, err)
	}
	mux := http.NewServeMux()
	service.Register(mux)
	get := func(path string, expected int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != expected {
			t.Fatalf("GET %s status %d, expected %d: %s", path, w.Code, expected, w.Body)
		}
		return w
	}
	baseURL := "/template/" + id
	list := get("/api/templates?category=journals&by=name&order=asc&q="+strings.Split(name, " ")[1], http.StatusOK)
	var items struct {
		Total     int `json:"totalSize"`
		Templates []ListItem
	}
	if err := json.Unmarshal(list.Body.Bytes(), &items); err != nil || items.Total != 1 || len(items.Templates) != 1 || items.Templates[0].Author != "An author" {
		t.Fatalf("template list %+v, %v", items, err)
	}
	get("/api/templates?by=owner", http.StatusBadRequest)
	if w := get(baseURL+"/preview?version=1", http.StatusOK); !bytes.Equal(w.Body.Bytes(), pdf) {
		t.Fatal("preview PDF differs from build")
	}
	for _, style := range []string{"thumbnail", "preview"} {
		w := get(baseURL+"/preview?version=1&style="+style, http.StatusOK)
		if w.Header().Get("Content-Type") != "image/jpeg" || !bytes.Equal(w.Body.Bytes(), preview.Bytes()) {
			t.Fatalf("unexpected %s data", style)
		}
	}
	get(baseURL+"/preview?version=1&style=unknown", http.StatusNotFound)
	root, err := projectService.OpenProject(ctx, manager, project.ID)
	if err != nil || root.RootDocID == nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE syntrofic_tex.project_entries SET body='later private draft' WHERE project_id=$1 AND id=$2`, project.ID, *root.RootDocID); err != nil {
		t.Fatal(err)
	}
	body := get(baseURL+"/zip?version=1", http.StatusOK).Body.Bytes()
	zip, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string][]byte{}
	for _, file := range zip.File {
		reader, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		byName[file.Name], err = io.ReadAll(reader)
		reader.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := byName["unused/"]; !ok || len(byName[snapshot.RootDocumentPath]) == 0 || bytes.Contains(byName[snapshot.RootDocumentPath], []byte("later private draft")) {
		t.Fatal("ZIP did not preserve the immutable compiled tree")
	}
	var encoded []byte
	if err := db.QueryRowContext(ctx, `SELECT source_snapshot FROM syntrofic_tex.templates WHERE id=$1`, id).Scan(&encoded); err != nil {
		t.Fatal(err)
	}
	stored, err := decodeSnapshot(encoded)
	if err != nil {
		t.Fatal(err)
	}
	clone, err := projectService.CreateFromTemplate(ctx, reader, detail.Name, detail.Language, stored)
	if err != nil {
		t.Fatal(err)
	}
	view, err := projectService.OpenProject(ctx, reader, clone)
	if err != nil || view.Name != name || view.Compiler != snapshot.Compiler || view.SpellCheckLanguage != "de_DE" || view.RootDocID == nil {
		t.Fatalf("cloned editor view %+v, %v", view, err)
	}
	if _, err := projectService.OpenProject(ctx, outsider, clone); !errors.Is(err, projects.ErrNotFound) && !errors.Is(err, projects.ErrForbidden) {
		t.Fatalf("cloned project should be private: %v", err)
	}
	form.Override = true
	if currentID, err := service.publish(ctx, manager, project.ID, form); err != nil || currentID != id {
		t.Fatalf("republish id %s, err %v", currentID, err)
	}
	get(baseURL+"/preview?version=1", http.StatusNotFound)
	get(baseURL+"/preview?version=2", http.StatusOK)
	renamed := name + " edited"
	if t2, err := service.edit(ctx, manager, id, Form{Name: &renamed}); err != nil || t2.Name != renamed || t2.Version != "2" {
		t.Fatalf("edit template %+v, %v", t2, err)
	}
	if err := service.delete(ctx, manager, id, "1"); !errors.Is(err, projects.ErrNotFound) {
		t.Fatalf("stale deletion did not fail: %v", err)
	}
	if err := service.delete(ctx, manager, id, "2"); err != nil {
		t.Fatal(err)
	}
	get(baseURL+"/preview?version=2", http.StatusNotFound)
	if len(memoryImages.objects) != 0 {
		t.Fatal("retired gallery images still stored")
	}
}

type previewFixture struct {
	mu      sync.Mutex
	objects map[string][]byte
	nextID  int
}

func (f *previewFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == "POST" && r.URL.Path == "/v1/tokens":
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "local-token", "expires_at": time.Now().Add(time.Hour)})
	case r.Method == "POST" && r.URL.Path == "/v1/objects":
		if err := r.ParseMultipartForm(2 << 20); err != nil || r.FormValue("options") != `{"visibility":"private"}` {
			http.Error(w, "bad test payload", 400)
			return
		}
		file, _, err := r.FormFile("file")
		if err != nil {
			http.Error(w, "bad test file", 400)
			return
		}
		defer file.Close()
		data, err := io.ReadAll(file)
		if err != nil {
			http.Error(w, "unreadable test file", 400)
			return
		}
		f.nextID++
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", f.nextID)
		f.objects[id] = data
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"object_id": id, "visibility": "private", "bytes": len(data)})
	case strings.HasPrefix(r.URL.Path, "/v1/objects/"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/objects/"), "/content")
		if r.Method == http.MethodDelete {
			delete(f.objects, id)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if data, ok := f.objects[id]; ok && r.Method == http.MethodGet {
			_, _ = w.Write(data)
			return
		}
		fallthrough
	default:
		http.NotFound(w, r)
	}
}
