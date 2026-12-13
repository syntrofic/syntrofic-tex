package compilejobs

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/texprofiles"
)

func TestPrepareInputUsesExactRequestedDocument(t *testing.T) {
	snapshot := projects.Snapshot{
		RootDocumentPath: "main.tex", Compiler: "pdflatex", Revision: 2,
		Files: []projects.SnapshotFile{
			{ID: "main", Kind: "doc", Path: "main.tex", Content: []byte("first"), Version: 1},
			{ID: "chapter", Kind: "doc", Path: "chapters/正文.tex", Content: []byte("second"), Version: 7},
		},
	}
	input, err := prepareInput(snapshot, compileRequest{RootDocumentID: "chapter", RootResourcePath: "/chapters/正文.tex", Compiler: "xelatex"})
	if err != nil || input.Snapshot.Compiler != "xelatex" || input.Snapshot.RootDocumentPath != "chapters/正文.tex" ||
		input.Snapshot.Files[1].Version != 7 || string(input.Snapshot.Files[1].Content) != "second" {
		t.Fatal("compile input did not preserve source version and selected entry point")
	}
	if _, err := prepareInput(snapshot, compileRequest{RootDocumentID: "main", RootResourcePath: "/chapters/正文.tex"}); !errors.Is(err, errInvalidMainFile) {
		t.Fatal("inconsistent root ID and path were accepted")
	}
	snapshot.Files = append(snapshot.Files, projects.SnapshotFile{ID: "duplicate", Kind: "doc", Path: "chapters"})
	if _, err := prepareInput(snapshot, compileRequest{}); !errors.Is(err, errInvalidInput) {
		t.Fatal("accepted both a file and directory of the same path")
	}
}

func TestRescueStuckJobsAfterExceedsCompileTimeout(t *testing.T) {
	base, err := texprofiles.Parse("", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, rawSeconds := range []string{"", "30", "600"} {
		catalog, err := base.WithCompileTimeout(rawSeconds)
		if err != nil {
			t.Fatal(err)
		}
		compileWorkerLimit := compileTimeout(catalog, 0) + time.Minute
		maxOverrideWorkerLimit := time.Duration(accountfeatures.MaxCompileTimeout)*time.Second + time.Minute
		rescue := rescueStuckJobsAfter(catalog)
		if rescue <= compileWorkerLimit || rescue <= maxOverrideWorkerLimit {
			t.Fatalf("timeout=%q: rescue %v <= worker timeout (%v / %v)", rawSeconds, rescue, compileWorkerLimit, maxOverrideWorkerLimit)
		}
		if rescue < 5*time.Minute {
			t.Fatalf("timeout=%q: rescue %v < 5m", rawSeconds, rescue)
		}
	}
}

func TestCompileAndCancelWithPostgres(t *testing.T) {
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
	defer db.Close()
	if err := postgres.Migrate(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	var raw [12]byte
	rand.Read(raw[:])
	userID := hex.EncodeToString(raw[:])
	rand.Read(raw[:])
	otherID := hex.EncodeToString(raw[:])
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users (id, issuer, subject) VALUES ($1, 'compile-test', $1), ($2, 'compile-test', $2)`, userID, otherID); err != nil {
		t.Fatal(err)
	}
	projectService := projects.New(db)
	catalog, err := projectService.CompileProfiles().WithCompileTimeout("231")
	if err != nil {
		t.Fatal(err)
	}
	projectService.SetCompileProfiles(catalog)
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.account_feature_overrides(user_id,compile_timeout) VALUES($1,97)`, userID); err != nil {
		t.Fatal(err)
	}
	project, err := projectService.Create(ctx, userID, "Snapshot and cancel", "example")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := projectService.Snapshot(ctx, userID, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	root := fileAt(snapshot, snapshot.RootDocumentPath)
	if root.Kind != "doc" || root.Path != snapshot.RootDocumentPath {
		t.Fatal("unexpected starter project")
	}

	service, err := New(db, projectService)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	service.register(mux, func(r *http.Request) (string, bool) {
		id := r.Header.Get("X-Test-User")
		return id, id != ""
	})
	projectPath := "/project/" + project.ID
	compilePath := projectPath + "/compile"
	compileResponse := func(method, endpoint, actor, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, endpoint, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("X-Test-User", actor)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}
	if w := compileResponse(http.MethodPost, compilePath, otherID, "{}"); w.Code != http.StatusForbidden {
		t.Fatalf("outsider compile status %d", w.Code)
	}
	const replacement = "updated after queueing"
	initialCompile := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		initialCompile <- compileResponse(http.MethodPost, compilePath+"?file_line_errors=true", userID, `{"compiler":"xelatex"}`)
	}()
	for {
		var queued bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM syntrofic_tex.compile_builds WHERE project_id = $1 AND status = 'queued')`, project.ID).Scan(&queued); err != nil {
			t.Fatal(err)
		}
		if queued {
			break
		}
		select {
		case w := <-initialCompile:
			t.Fatalf("compile ended before queueing: HTTP %d", w.Code)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE syntrofic_tex.project_entries SET body = $3, version = version + 1 WHERE project_id = $1 AND id = $2`, project.ID, root.ID, replacement); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE syntrofic_tex.account_feature_overrides SET compile_timeout=122 WHERE user_id=$1`, userID); err != nil {
		t.Fatal(err)
	}
	var queuedData []byte
	if err := db.QueryRowContext(ctx, `
		SELECT input FROM syntrofic_tex.compile_builds WHERE project_id = $1 AND status = 'queued'`, project.ID).Scan(&queuedData); err != nil {
		t.Fatal(err)
	}
	var queuedInput Input
	if err := json.Unmarshal(queuedData, &queuedInput); err != nil {
		t.Fatal(err)
	}
	queuedImage := fileAt(queuedInput.Snapshot, "frog.jpg")
	if queuedImage.Image == nil || queuedImage.Image.Builtin == "" || len(queuedImage.Content) != 0 {
		t.Fatal("stored compile image must use an immutable reference")
	}

	const pdf = "%PDF-1.7\nfixture PDF"
	captured := make(chan Input, 2)
	executorStopped := make(chan struct{})
	workerResult := make(chan error, 1)
	workerCtx, stopWorker := context.WithCancel(ctx)
	defer stopWorker()
	var calls atomic.Int32
	go func() {
		workerResult <- service.RunWorker(workerCtx, fakeExecutor(func(ctx context.Context, input Input) (Result, error) {
			captured <- input
			if calls.Add(1) == 1 {
				return Result{Status: StatusSuccess, Files: map[string][]byte{
					"output.pdf": []byte(pdf), "output.log": []byte("fixture log"),
				}}, nil
			}
			<-ctx.Done()
			close(executorStopped)
			return Result{}, ctx.Err()
		}), 1)
	}()
	first := awaitChannel(t, ctx, captured)
	firstRoot := fileAt(first.Snapshot, root.Path)
	if firstRoot.Version != root.Version || !bytes.Equal(firstRoot.Content, root.Content) ||
		first.Snapshot.Compiler != "xelatex" || !first.FileLineErrors || first.TimeoutSeconds != 97 {
		t.Fatal("worker loaded edited contents instead of the captured input")
	}
	if content := fileAt(first.Snapshot, "frog.jpg").Content; len(content) == 0 || !bytes.Equal(content, fileAt(snapshot, "frog.jpg").Content) {
		t.Fatal("worker did not restore exact referenced image bytes")
	}
	compiled := decodeResponse(t, awaitChannel(t, ctx, initialCompile))
	if compiled.Status != StatusSuccess || len(compiled.OutputFiles) != 2 || compiled.OutputFilesArchive == nil {
		t.Fatalf("unexpected compile response: status %q and %d artifacts", compiled.Status, len(compiled.OutputFiles))
	}
	pdfURL := outputURL(project.ID, compiled.BuildID, "output.pdf")
	if w := compileResponse(http.MethodGet, pdfURL, userID, ""); w.Code != http.StatusOK || w.Body.String() != pdf || w.Header().Get("Content-Type") != "application/pdf" {
		t.Fatalf("PDF output returned HTTP %d (%q)", w.Code, w.Header().Get("Content-Type"))
	}
	if w := compileResponse(http.MethodGet, pdfURL, otherID, ""); w.Code != http.StatusNotFound {
		t.Fatalf("outsider PDF output returned HTTP %d", w.Code)
	}
	archive := compileResponse(http.MethodGet, compiled.OutputFilesArchive.URL, userID, "")
	if archive.Code != http.StatusOK {
		t.Fatalf("archive returned HTTP %d", archive.Code)
	}
	bundle, err := zip.NewReader(bytes.NewReader(archive.Body.Bytes()), int64(archive.Body.Len()))
	if err != nil || len(bundle.File) != 2 || bundle.File[0].Name != "output.log" || bundle.File[1].Name != "output.pdf" {
		t.Fatal("archive did not contain both compilation artifacts")
	}

	secondCompile := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		secondCompile <- compileResponse(http.MethodPost, compilePath, userID, "{}")
	}()
	second := awaitChannel(t, ctx, captured)
	if string(fileAt(second.Snapshot, root.Path).Content) != replacement || second.TimeoutSeconds != 122 {
		t.Fatal("new compile failed to read the latest content and owner limit")
	}
	busy := decodeResponse(t, compileResponse(http.MethodPost, compilePath, userID, "{}"))
	if busy.Status != "too-recently-compiled" {
		t.Fatalf("concurrent compile returned %q", busy.Status)
	}
	if w := compileResponse(http.MethodPost, compilePath+"/stop", userID, "{}"); w.Code != http.StatusOK {
		t.Fatalf("cancel returned HTTP %d", w.Code)
	}
	awaitChannel(t, ctx, executorStopped)
	terminated := decodeResponse(t, awaitChannel(t, ctx, secondCompile))
	if terminated.Status != StatusTerminated || terminated.BuildID != second.BuildID {
		t.Fatalf("cancelled compile returned %q", terminated.Status)
	}
	stopWorker()
	if err := awaitChannel(t, ctx, workerResult); err != nil {
		t.Fatal(err)
	}
}

func fileAt(snapshot projects.Snapshot, name string) projects.SnapshotFile {
	for _, file := range snapshot.Files {
		if file.Path == name {
			return file
		}
	}
	return projects.SnapshotFile{}
}

type fakeExecutor func(context.Context, Input) (Result, error)

func (f fakeExecutor) Compile(ctx context.Context, input Input) (Result, error) { return f(ctx, input) }

func awaitChannel[T any](t *testing.T, ctx context.Context, c <-chan T) T {
	t.Helper()
	select {
	case result := <-c:
		return result
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		var zero T
		return zero
	}
}

func decodeResponse(t *testing.T, w *httptest.ResponseRecorder) response {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("compile returned HTTP %d", w.Code)
	}
	var value response
	if err := json.NewDecoder(w.Body).Decode(&value); err != nil && !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	return value
}
