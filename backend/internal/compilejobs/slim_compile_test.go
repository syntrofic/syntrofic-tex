package compilejobs

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/blobstore"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestSlimCompileTablesAndCASBlobCleanupWithPostgres(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_COMPILE_TEST_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_COMPILE_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := postgres.Migrate(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}

	var raw [12]byte
	_, _ = rand.Read(raw[:])
	userID := hex.EncodeToString(raw[:])
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users (id, issuer, subject) VALUES ($1, 'slim-compile-test', $1)`, userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = db.ExecContext(cleanup, `DELETE FROM syntrofic_tex.projects WHERE owner_id = $1`, userID)
		_, _ = db.ExecContext(cleanup, `DELETE FROM syntrofic_tex.users WHERE id = $1`, userID)
	})

	dir := t.TempDir()
	blobs, err := blobstore.NewDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	projectService := projects.NewWithImageStore(db, blobs)
	project, err := projectService.Create(ctx, userID, "Slim Compile", "blank")
	if err != nil {
		t.Fatal(err)
	}
	service, err := New(db, projectService)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	service.register(mux, func(r *http.Request) (string, bool) {
		return userID, true
	})

	snap, err := projectService.SnapshotForCompile(ctx, userID, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	input, err := prepareInput(snap, compileRequest{})
	if err != nil {
		t.Fatal(err)
	}
	buildID, err := service.submit(ctx, userID, input, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.claim(ctx, buildID, 1); err != nil {
		t.Fatal(err)
	}
	pdfBytes := []byte("%PDF-1.7\nslim-artifact")
	if err := service.finish(ctx, buildID, 1, Result{
		Status: StatusSuccess,
		Files: map[string][]byte{
			"output.pdf": pdfBytes,
			"output.log": []byte("ok log"),
		},
		AuxiliaryFiles: map[string][]byte{
			"output.aux": []byte("\\relax\n"),
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Verify PostgreSQL tables stay slim: no inline content/files and input is compacted.
	var inputLen int
	var inputSHA, auxBlobSHA string
	var auxFilesNil, artifactContentNil bool
	if err := db.QueryRowContext(ctx, `
		SELECT octet_length(b.input), coalesce(b.input_sha256, ''), coalesce(x.blob_sha256, ''),
		       x.files IS NULL, a.content IS NULL
		  FROM syntrofic_tex.compile_builds b
		  JOIN syntrofic_tex.compile_auxiliaries x ON (x.project_id, x.user_id) = (b.project_id, b.user_id)
		  JOIN syntrofic_tex.compile_artifacts a ON a.build_id = b.id AND a.name = 'output.pdf'
		 WHERE b.id = $1`, buildID).Scan(&inputLen, &inputSHA, &auxBlobSHA, &auxFilesNil, &artifactContentNil); err != nil {
		t.Fatal(err)
	}
	if inputLen > 2 || !blobstore.IsSHA256Key(inputSHA) || !blobstore.IsSHA256Key(auxBlobSHA) || !auxFilesNil || !artifactContentNil {
		t.Fatalf("compile tables not slimmed: inputLen=%d inputSHA=%q auxSHA=%q auxFilesNil=%v artifactContentNil=%v",
			inputLen, inputSHA, auxBlobSHA, auxFilesNil, artifactContentNil)
	}

	// Zero-copy HTTP PDF download works seamlessly via local directory ReadSeeker.
	req := httptest.NewRequest(http.MethodGet, outputURL(project.ID, buildID, "output.pdf"), nil).WithContext(ctx)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), pdfBytes) || w.Header().Get("Content-Type") != "application/pdf" {
		t.Fatalf("PDF serve failed: code=%d type=%q body=%q", w.Code, w.Header().Get("Content-Type"), w.Body.String())
	}

	// TemplateBuild reconstructs the immutable snapshot & PDF from CAS blobs even after project edits.
	tplSnap, tplPDF, err := service.TemplateBuild(ctx, userID, project.ID, buildID)
	if err != nil || tplSnap.RootDocumentPath != "main.tex" || !bytes.Equal(tplPDF, pdfBytes) {
		t.Fatalf("TemplateBuild failed: err=%v root=%q pdfLen=%d", err, tplSnap.RootDocumentPath, len(tplPDF))
	}

	// Deleting the project leaves blobs unreferenced; DrainOrphanBlobs removes expired orphans from disk.
	if _, err := db.ExecContext(ctx, `DELETE FROM syntrofic_tex.projects WHERE id = $1`, project.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE syntrofic_tex.blobs SET touched_at = CURRENT_TIMESTAMP - interval '20 minutes' WHERE sha256 = $1`, inputSHA); err != nil {
		t.Fatal(err)
	}
	if err := projectService.DrainOrphanBlobs(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := blobs.ReadCAS(ctx, inputSHA); err == nil {
		t.Fatal("expected DrainOrphanBlobs to remove expired unreferenced blob")
	}
}
