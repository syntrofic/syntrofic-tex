package collaboration

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deln0r/ygo"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestEditorUploadPreservesDocumentStateAndFileRevisions(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_TEST_PROJECTS_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_PROJECTS_DATABASE_URL for editor upload integration")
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
	seedUser := func() string {
		t.Helper()
		var value [12]byte
		rand.Read(value[:])
		user := hex.EncodeToString(value[:])
		if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users(id,issuer,subject) VALUES ($1,'upload-fixture',$1)`, user); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, user)
			_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id=$1`, user)
		})
		return user
	}
	owner, reader := seedUser(), seedUser()
	fixture := &editorPrivateImages{}
	srv := httptest.NewServer(http.HandlerFunc(fixture.serve))
	t.Cleanup(srv.Close)
	images, err := projects.NewImageStore(srv.URL, "local-fixture", "local-fixture")
	if err != nil {
		t.Fatal(err)
	}
	service := projects.NewWithImageStore(db, images)
	store := NewStore(db)
	service.ConfigureUploadDocumentWriter(store.ReplaceDocumentInTx)
	var events []string
	var replacement projects.UploadedDocument
	service.ConfigureTreeEvents(func(_ context.Context, _ string, name string, args ...any) {
		events = append(events, name)
		if name == "documentReplaced" {
			replacement = args[0].(projects.UploadedDocument)
		}
	})
	project, err := service.Create(ctx, owner, "Upload test", "blank")
	if err != nil {
		t.Fatal(err)
	}
	other, err := service.Create(ctx, owner, "Unrelated upload fixture", "blank")
	if err != nil {
		t.Fatal(err)
	}
	otherView, err := service.OpenProject(ctx, owner, other.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_members(project_id,user_id,role) VALUES ($1,$2,'readOnly')`,
		project.ID, reader); err != nil {
		t.Fatal(err)
	}
	view, err := service.OpenProject(ctx, owner, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	base := "/project/" + project.ID
	root := view.RootFolder[0].ID
	mux := http.NewServeMux()
	service.Register(mux, func(r *http.Request) (string, bool) {
		user := r.Header.Get("X-Test-User")
		return user, user != ""
	})
	type uploadResponse struct {
		Success bool   `json:"success"`
		ID      string `json:"entity_id"`
		Kind    string `json:"entity_type"`
		Hash    string `json:"hash"`
		Error   string `json:"error"`
	}
	upload := func(user, endpoint, name, relative, target string, data []byte, expected int) uploadResponse {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		for key, value := range map[string]string{"name": name, "relativePath": relative, "targetFolderId": target, "type": "application/octet-stream"} {
			if err := form.WriteField(key, value); err != nil {
				t.Fatal(err)
			}
		}
		part, err := form.CreateFormFile("qqfile", "ignored-browser-filename.bin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", endpoint, &body)
		req.Header.Set("Content-Type", form.FormDataContentType())
		req.Header.Set("X-Test-User", user)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		var result uploadResponse
		if w.Code != expected || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Success != (expected == http.StatusOK) {
			t.Fatalf("upload %s: status=%d expected=%d body=%s", name, w.Code, expected, w.Body.Bytes())
		}
		return result
	}
	endpoint := base + "/upload"
	upload(reader, endpoint, "unauthorized.tex", "null", root, []byte("denied"), 403)
	if result := upload(owner, endpoint, "distant.tex", "null", otherView.RootFolder[0].ID, []byte("denied"), 422); result.Error != "folder_not_found" {
		t.Fatalf("cross-project target error %q", result.Error)
	}
	if result := upload(owner, endpoint, "escape.tex", "folder/%2e%2e/escape.tex", root, nil, 422); result.Error != "invalid_filename" {
		t.Fatalf("invalid relative path error %q", result.Error)
	}
	original := upload(owner, endpoint+"?folder_id="+root, "章节.tex", "/目录/deep/章节.tex", "", []byte("中文\r\n第二行\r第三行"), 200)
	if original.Kind != "doc" || !slices.Equal(events, []string{"reciveNewFolder", "reciveNewFolder", "reciveNewDoc"}) {
		t.Fatalf("unexpected initial upload type and events: %s %v", original.Kind, events)
	}
	if imported, err := service.ReadDocument(ctx, reader, project.ID, original.ID); err != nil || imported.Content != "中文\n第二行\n第三行" {
		t.Fatalf("document newline normalization: %+v %v", imported, err)
	}
	second := upload(owner, endpoint, "notes.txt", "目录/deep/notes.txt", root, []byte("caf\xe9"), 200)
	if imported, err := service.ReadDocument(ctx, reader, project.ID, second.ID); err != nil || imported.Content != "café" {
		t.Fatalf("Latin-1 upload: %+v %v", imported, err)
	}
	name := Name(project.ID, original.ID)
	if err := store.Seed(ctx, name); err != nil {
		t.Fatal(err)
	}
	_, before, err := store.ReadState(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	overwrite := upload(owner, endpoint, "章节.tex", "目录/deep/章节.tex", root, []byte("新内容\n第三行"), 200)
	if overwrite.ID != original.ID || replacement.Version != 1 || replacement.AuthorID != owner {
		t.Fatal("replacement did not retain original document ID or materialized version")
	}
	replica := ygo.NewDoc()
	if err := ygo.ApplyUpdate(replica, before); err != nil {
		t.Fatal(err)
	}
	if err := ygo.ApplyUpdate(replica, replacement.Update); err != nil || ygo.NewText(replica, "latex").String() != "新内容\n第三行" {
		t.Fatalf("uploaded replacement failed on an already open replica: %v", err)
	}
	var historyVersions int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM syntrofic_tex.history_entries e
		JOIN syntrofic_tex.history_revisions r ON r.project_id=e.project_id AND r.version=e.since_version
		WHERE e.project_id=$1 AND e.entry_id=$2 AND r.origin->>'kind'='upload'`, project.ID, original.ID).Scan(&historyVersions); err != nil || historyVersions != 2 {
		t.Fatalf("upload history versions=%d: %v", historyVersions, err)
	}
	binary := upload(owner, endpoint, "章节.tex", "目录/deep/章节.tex", root, []byte{0, 1, 2}, 200)
	if binary.Kind != "file" || binary.ID == original.ID || binary.Hash == "" {
		t.Fatal("doc-to-file conversion did not replace the entity")
	}
	text := upload(owner, endpoint, "章节.tex", "目录/deep/章节.tex", root, []byte("editable again"), 200)
	if text.Kind != "doc" || text.ID == binary.ID {
		t.Fatal("file-to-doc conversion did not replace the entity")
	}
	if n := len(events); n < 4 || !slices.Equal(events[n-4:], []string{"removeEntity", "reciveNewFile", "removeEntity", "reciveNewDoc"}) {
		t.Fatalf("unexpected conversion events %v", events)
	}
	var imageData bytes.Buffer
	imageFile := image.NewRGBA(image.Rect(0, 0, 1, 1))
	imageFile.Set(0, 0, color.RGBA{G: 40, A: 255})
	if err := png.Encode(&imageData, imageFile); err != nil {
		t.Fatal(err)
	}
	imageUpload := upload(owner, endpoint, "figure.png", "null", root, imageData.Bytes(), 200)
	var private bool
	if err := db.QueryRowContext(ctx, `SELECT content IS NULL AND image_object_id IS NOT NULL FROM syntrofic_tex.project_attachments
		WHERE project_id=$1 AND entry_id=$2`, project.ID, imageUpload.ID).Scan(&private); err != nil || !private {
		t.Fatalf("image bytes were not stored privately: %v", err)
	}
	req := httptest.NewRequest("GET", base+"/file/"+imageUpload.ID, nil)
	req.Header.Set("X-Test-User", reader)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), imageData.Bytes()) {
		t.Fatal("authorized image download lost original bytes")
	}
}

type editorPrivateImages struct {
	mu      sync.Mutex
	content []byte
}

func (fixture *editorPrivateImages) serve(w http.ResponseWriter, r *http.Request) {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	const imageID = "89751100-1253-47e3-bfb3-bb1947b50f35"
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/v1/tokens" {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "local-editor-image", "expires_at": time.Now().Add(time.Hour)})
		return
	}
	if r.Header.Get("Authorization") != "Bearer local-editor-image" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch {
	case r.Method == "POST" && r.URL.Path == "/v1/objects":
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		defer r.MultipartForm.RemoveAll()
		file, _, err := r.FormFile("file")
		if err != nil || r.FormValue("options") != `{"visibility":"private"}` || r.Header.Get("Idempotency-Key") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		defer file.Close()
		fixture.content, err = io.ReadAll(file)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"object_id": imageID, "visibility": "private", "public_url": nil, "bytes": len(fixture.content)})
	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v1/objects/"+imageID+"/content"):
		_, _ = w.Write(fixture.content)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}
