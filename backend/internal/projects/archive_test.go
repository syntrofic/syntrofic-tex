package projects

import (
	"archive/zip"
	"bytes"
	"context"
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

	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

type zipFixture struct {
	name string
	data []byte
	mode os.FileMode
}

func makeZIP(t *testing.T, files ...zipFixture) []byte {
	t.Helper()
	var data bytes.Buffer
	w := zip.NewWriter(&data)
	for _, file := range files {
		header := &zip.FileHeader{Name: file.name, Method: zip.Deflate}
		if file.mode != 0 {
			header.SetMode(file.mode)
		}
		out, err := w.CreateHeader(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := out.Write(file.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

func TestPlanZIPRejectsUnsafeAndConflictingEntries(t *testing.T) {
	tests := [][]zipFixture{
		{{name: "../main.tex"}},
		{{name: "/main.tex"}},
		{{name: `C:\main.tex`}},
		{{name: "paper//main.tex"}},
		{{name: "paper/./main.tex"}},
		{{name: "main.tex", mode: os.ModeSymlink | 0700}},
		{{name: "same.tex"}, {name: "same.tex"}},
		{{name: "one/main.tex"}, {name: "one"}},
	}
	for _, files := range tests {
		data := makeZIP(t, files...)
		t.Run(files[0].name, func(t *testing.T) {
			if _, err := planArchive(bytes.NewReader(data), int64(len(data))); err == nil {
				t.Fatal("invalid archive accepted")
			}
		})
	}
}

type imageFixtureServer struct {
	mu        sync.Mutex
	objects   map[string][]byte
	failsRead bool
	writes    int
}

const imageFixtureID = "12345678-1234-4abc-8abc-123456789abc"
const failedImageFixtureID = "12345678-1234-4abc-8abc-123456789abd"

func (mock *imageFixtureServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	mock.mu.Lock()
	defer mock.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == "POST" && r.URL.Path == "/v1/tokens":
		var input map[string]string
		if json.NewDecoder(r.Body).Decode(&input) != nil || input["name"] != "test-app" || input["password"] != "temporary-test-value" {
			w.WriteHeader(401)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "temporary-test-token", "expires_at": time.Now().Add(time.Hour)})
	case r.Header.Get("Authorization") != "Bearer temporary-test-token":
		w.WriteHeader(401)
	case r.Method == "POST" && r.URL.Path == "/v1/objects":
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			w.WriteHeader(400)
			return
		}
		defer r.MultipartForm.RemoveAll()
		f, _, err := r.FormFile("file")
		if err != nil || r.FormValue("options") != `{"visibility":"private"}` || r.Header.Get("Idempotency-Key") == "" {
			w.WriteHeader(400)
			return
		}
		defer f.Close()
		content, err := io.ReadAll(f)
		if err != nil {
			w.WriteHeader(500)
			return
		}
		objectID := imageFixtureID
		if mock.failsRead {
			objectID = failedImageFixtureID
		}
		mock.objects[objectID] = content
		mock.writes++
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(map[string]any{"object_id": objectID, "visibility": "private", "public_url": nil, "bytes": len(content)})
	case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/content"):
		if mock.failsRead {
			w.WriteHeader(500)
			return
		}
		_, _ = w.Write(mock.objects[imageFixtureID])
	case r.Method == "DELETE" && strings.HasPrefix(r.URL.Path, "/v1/objects/"):
		delete(mock.objects, strings.TrimPrefix(r.URL.Path, "/v1/objects/"))
		w.WriteHeader(204)
	default:
		w.WriteHeader(404)
	}
}

func TestProjectZIPArchiveImport(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_TEST_PROJECTS_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_PROJECTS_DATABASE_URL for the disposable PostgreSQL integration test")
	}
	ctx := t.Context()
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := postgres.Migrate(ctx, db, slog.Default()); err != nil {
		t.Fatal(err)
	}
	userID := id()
	_, err = db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users (id,issuer,subject) VALUES ($1,'http://localhost',$1)`, userID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// This test uses a dedicated, temporary local database.
		cleanupCtx := context.Background()
		if _, err := db.ExecContext(cleanupCtx, `DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, userID); err != nil {
			t.Error(err)
		}
		if _, err := db.ExecContext(cleanupCtx, `DELETE FROM syntrofic_tex.users WHERE id=$1`, userID); err != nil {
			t.Error(err)
		}
	})
	var pngData bytes.Buffer
	picture := image.NewRGBA(image.Rect(0, 0, 3, 2))
	picture.SetRGBA(0, 0, color.RGBA{R: 255, A: 255})
	if err := png.Encode(&pngData, picture); err != nil {
		t.Fatal(err)
	}

	mock := &imageFixtureServer{objects: map[string][]byte{}}
	imageServer := httptest.NewServer(http.HandlerFunc(mock.serveHTTP))
	defer imageServer.Close()
	images, err := NewImageStore(imageServer.URL, "test-app", "temporary-test-value")
	if err != nil {
		t.Fatal(err)
	}
	service := NewWithImageStore(db, images)
	mux := http.NewServeMux()
	service.Register(mux, func(*http.Request) (string, bool) { return userID, true })

	doUpload := func(archive []byte) *httptest.ResponseRecorder {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		if err := form.WriteField("name", "Example.zip"); err != nil {
			t.Fatal(err)
		}
		part, err := form.CreateFormFile("qqfile", "Example.zip")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(archive); err != nil {
			t.Fatal(err)
		}
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", "/project/new/upload", &body)
		req.Header.Set("Content-Type", form.FormDataContentType())
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}
	paper := []byte("\\documentclass{article}\r\n\\title{Imported document}\r\n你好😀\r\n")
	rawBinary := []byte{0, 2, 127, 255, 0}
	archive := makeZIP(t,
		zipFixture{name: "wrapper/main.tex", data: paper},
		zipFixture{name: "wrapper/empty/", mode: os.ModeDir | 0755},
		zipFixture{name: "wrapper/sections/section.tex", data: []byte("a section\r\n")},
		zipFixture{name: "wrapper/assets/data.bin", data: rawBinary},
		zipFixture{name: "wrapper/assets/figure.png", data: pngData.Bytes()},
	)
	w := doUpload(archive)
	var result uploadResult
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || !result.Success || !objectID.MatchString(result.ProjectID) {
		t.Fatalf("upload failed %d %s", w.Code, w.Body.String())
	}
	snapshot, err := service.Snapshot(ctx, userID, result.ProjectID)
	if err != nil || snapshot.Name != "Imported document" || snapshot.RootDocumentPath != "main.tex" {
		t.Fatalf("snapshot: %v %+v", err, snapshot)
	}
	view, err := service.OpenProject(ctx, userID, result.ProjectID)
	if err != nil || !slices.ContainsFunc(view.RootFolder[0].Folders, func(f Folder) bool { return f.Name == "empty" }) {
		t.Fatalf("empty folder was not retained: %v", err)
	}
	wanted := map[string][]byte{
		"main.tex": paper, "sections/section.tex": []byte("a section\r\n"),
		"assets/data.bin": rawBinary, "assets/figure.png": pngData.Bytes(),
	}
	if len(snapshot.Files) != len(wanted) {
		t.Fatalf("unexpected snapshot file count %d", len(snapshot.Files))
	}
	for _, file := range snapshot.Files {
		if !bytes.Equal(file.Content, wanted[file.Path]) {
			t.Fatalf("incorrect content for %q", file.Path)
		}
		if file.Kind == "file" {
			request := httptest.NewRequest("GET", "/project/"+result.ProjectID+"/file/"+file.ID, nil)
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, request)
			if response.Code != 200 || !bytes.Equal(response.Body.Bytes(), wanted[file.Path]) {
				t.Fatalf("binary download: %d %s", response.Code, response.Body.String())
			}
		}
	}
	compileSnapshot, err := service.SnapshotForCompile(ctx, userID, result.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range compileSnapshot.Files {
		if file.Path == "assets/figure.png" && (file.Content != nil || file.Image == nil || file.Size() != len(wanted[file.Path])) {
			t.Fatalf("compile snapshot should retain only the image reference: %+v", file)
		}
		content, err := service.ResolveImage(ctx, file)
		if err != nil || !bytes.Equal(content, wanted[file.Path]) {
			t.Fatalf("snapshot file or private image did not resolve: %s %v", file.Path, err)
		}
	}
	var binaryCount, referenceCount int
	err = db.QueryRowContext(ctx, `
		SELECT count(content),count(image_object_id)
		FROM syntrofic_tex.project_attachments WHERE project_id=$1`, result.ProjectID).Scan(&binaryCount, &referenceCount)
	if err != nil || binaryCount != 1 || referenceCount != 1 {
		t.Fatalf("unexpected attachment storage %d %d %v", binaryCount, referenceCount, err)
	}
	mock.mu.Lock()
	imageVerified := mock.writes == 1 && bytes.Equal(mock.objects[imageFixtureID], pngData.Bytes())
	mock.mu.Unlock()
	if !imageVerified {
		t.Fatal("private object did not preserve uploaded bytes")
	}

	invalid := doUpload(makeZIP(t, zipFixture{name: "../main.tex", data: paper}))
	if invalid.Code != 422 || !strings.Contains(invalid.Body.String(), "Invalid ZIP") {
		t.Fatalf("dangerous archive: %d %s", invalid.Code, invalid.Body.String())
	}

	// Verify compensation on upload rollback independently of the committed object.
	mock.mu.Lock()
	mock.failsRead = true
	mock.mu.Unlock()
	failed := doUpload(archive)
	if failed.Code != 503 {
		t.Fatalf("failed private verification: %d %s", failed.Code, failed.Body.String())
	}
	mock.mu.Lock()
	imageCleaned := len(mock.objects) == 1 && bytes.Equal(mock.objects[imageFixtureID], pngData.Bytes())
	mock.mu.Unlock()
	if !imageCleaned {
		t.Fatal("failed archive left its staged image")
	}
	var total int
	err = db.QueryRowContext(ctx, `SELECT count(*) FROM syntrofic_tex.projects WHERE owner_id=$1`, userID).Scan(&total)
	if err != nil || total != 1 {
		t.Fatalf("failed archives left project rows: %d %v", total, err)
	}
}
