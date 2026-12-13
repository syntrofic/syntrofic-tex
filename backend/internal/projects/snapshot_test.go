package projects

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"log/slog"
	"os"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

func testPNGBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 12, G: 34, B: 56, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestSnapshotForCompileZeroImageReadAndFallbackBackfill(t *testing.T) {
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
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users (id, issuer, subject) VALUES ($1, 'http://localhost', $1)`, userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		_, _ = db.ExecContext(cleanupCtx, `DELETE FROM syntrofic_tex.projects WHERE owner_id = $1`, userID)
		_, _ = db.ExecContext(cleanupCtx, `DELETE FROM syntrofic_tex.users WHERE id = $1`, userID)
	})

	mock := &MemoryImages{Objects: map[string][]byte{}, SaveID: "12345678-1234-4abc-8abc-123456789abc"}
	store := NewMemoryImageStore(mock)
	service := NewWithImageStore(db, store)
	zipData := makeZIP(t,
		zipFixture{name: "main.tex", data: []byte(`\documentclass{article}\begin{document}Hi\end{document}`)},
		zipFixture{name: "fig.png", data: testPNGBytes(t)},
		zipFixture{name: "data.bin", data: []byte{1, 2, 3, 4}},
	)
	projectID, err := service.ImportZIP(ctx, userID, "Snapshot Zero Read.zip", bytes.NewReader(zipData), int64(len(zipData)))
	if err != nil {
		t.Fatal(err)
	}

	// Verify metadata was persisted on project_attachments and history_entries.
	var storedSize int
	var storedSHA string
	if err := db.QueryRowContext(ctx, `
		SELECT a.byte_size, a.content_sha256
		  FROM syntrofic_tex.project_attachments a
		  JOIN syntrofic_tex.project_entries e ON (e.project_id, e.id) = (a.project_id, a.entry_id)
		 WHERE a.project_id = $1 AND e.name = 'fig.png'`, projectID).Scan(&storedSize, &storedSHA); err != nil {
		t.Fatal(err)
	}
	if storedSize <= 0 || len(storedSHA) != 64 {
		t.Fatalf("unexpected cached metadata size=%d sha=%q", storedSize, storedSHA)
	}

	// SnapshotForCompile must not read image bytes from the image store when cached metadata is present.
	readerWithoutImageStore := New(db)
	snap, err := readerWithoutImageStore.SnapshotForCompile(ctx, userID, projectID)
	if err != nil {
		t.Fatalf("SnapshotForCompile unexpectedly needed image store: %v", err)
	}
	var imgFile SnapshotFile
	for _, f := range snap.Files {
		if f.Path == "fig.png" {
			imgFile = f
		}
	}
	if imgFile.Image == nil || imgFile.Image.SHA256 != storedSHA || imgFile.Image.Size != storedSize || imgFile.Content != nil {
		t.Fatalf("unexpected image snapshot reference: %+v", imgFile)
	}
	resolved, err := service.ResolveImage(ctx, imgFile)
	if err != nil || !bytes.Equal(resolved, testPNGBytes(t)) {
		t.Fatalf("ResolveImage mismatch: err=%v len=%d", err, len(resolved))
	}

	// SnapshotForWordCount must skip non-image binary attachments as well as images.
	wordSnap, err := readerWithoutImageStore.SnapshotForWordCount(ctx, userID, projectID)
	if err != nil {
		t.Fatal(err)
	}
	if len(wordSnap.Files) != 1 || wordSnap.Files[0].Path != "main.tex" {
		t.Fatalf("unexpected SnapshotForWordCount files: %+v", wordSnap.Files)
	}

	// Pre-migration fallback: clear content_sha256 and ensure SnapshotForCompile reads & backfills it.
	if _, err := db.ExecContext(ctx, `UPDATE syntrofic_tex.project_attachments SET content_sha256 = NULL WHERE project_id = $1`, projectID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.SnapshotForCompile(ctx, userID, projectID); err != nil {
		t.Fatal(err)
	}
	var backfilledSHA string
	if err := db.QueryRowContext(ctx, `
		SELECT a.content_sha256
		  FROM syntrofic_tex.project_attachments a
		  JOIN syntrofic_tex.project_entries e ON (e.project_id, e.id) = (a.project_id, a.entry_id)
		 WHERE a.project_id = $1 AND e.name = 'fig.png'`, projectID).Scan(&backfilledSHA); err != nil {
		t.Fatal(err)
	}
	if backfilledSHA != storedSHA {
		t.Fatalf("backfilled content_sha256 = %q, want %q", backfilledSHA, storedSHA)
	}
}
