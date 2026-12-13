package projects

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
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

const imageFixtureID = "12345678-1234-4abc-8abc-123456789abc"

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

	mock := &MemoryImages{Objects: map[string][]byte{}, SaveID: imageFixtureID}
	images := NewMemoryImageStore(mock)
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
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || !result.Success || !kernel.ValidObjectID(result.ProjectID) {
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
	if err != nil || binaryCount != 0 || referenceCount != 2 {
		t.Fatalf("unexpected attachment storage %d %d %v", binaryCount, referenceCount, err)
	}
	pngKey, binKey := sha256Hex(pngData.Bytes()), sha256Hex(rawBinary)
	mock.Lock()
	imageVerified := mock.Writes == 2 && bytes.Equal(mock.Objects[pngKey], pngData.Bytes()) && bytes.Equal(mock.Objects[binKey], rawBinary)
	mock.Unlock()
	if !imageVerified {
		t.Fatal("CAS blob store did not preserve uploaded bytes")
	}

	invalid := doUpload(makeZIP(t, zipFixture{name: "../main.tex", data: paper}))
	if invalid.Code != 422 || !strings.Contains(invalid.Body.String(), "Invalid ZIP") {
		t.Fatalf("dangerous archive: %d %s", invalid.Code, invalid.Body.String())
	}

	// Verify compensation on upload rollback cleans newly staged CAS blobs while retaining committed ones.
	uniqueBin := []byte{9, 8, 7, 6, 5}
	mixedArchive := makeZIP(t,
		zipFixture{name: "main.tex", data: paper},
		zipFixture{name: "assets/figure.png", data: pngData.Bytes()},
		zipFixture{name: "assets/new.bin", data: uniqueBin},
		zipFixture{name: "assets/second.bin", data: []byte{4, 3, 2, 1}},
	)
	mock.Lock()
	mock.FailWriteAfter = 3
	mock.Unlock()
	failed := doUpload(mixedArchive)
	if failed.Code != 503 {
		t.Fatalf("failed private verification: %d %s", failed.Code, failed.Body.String())
	}
	mock.Lock()
	_, keptNew := mock.Objects[sha256Hex(uniqueBin)]
	imageCleaned := len(mock.Objects) == 2 && !keptNew &&
		bytes.Equal(mock.Objects[pngKey], pngData.Bytes()) &&
		bytes.Equal(mock.Objects[binKey], rawBinary)
	mock.Unlock()
	if !imageCleaned {
		t.Fatal("failed archive left staged unreferenced blobs or removed committed blobs")
	}
	var total int
	err = db.QueryRowContext(ctx, `SELECT count(*) FROM syntrofic_tex.projects WHERE owner_id=$1`, userID).Scan(&total)
	if err != nil || total != 1 {
		t.Fatalf("failed archives left project rows: %d %v", total, err)
	}
}
