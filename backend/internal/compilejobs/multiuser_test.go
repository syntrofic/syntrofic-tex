package compilejobs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type streamingFakeExecutor struct {
	fn func(context.Context, Input) (Result, error)
}

func (s streamingFakeExecutor) Compile(ctx context.Context, input Input) (Result, error) {
	return s.fn(ctx, input)
}

func (s streamingFakeExecutor) StreamsSnapshotImages() bool { return true }

func TestMultiUserCoalescingCacheQueueAndStreamingWithPostgres(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_COMPILE_TEST_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_COMPILE_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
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

	const memberCount = 12
	users := make([]string, memberCount+1)
	for i := range users {
		var raw [12]byte
		rand.Read(raw[:])
		users[i] = hex.EncodeToString(raw[:])
		if _, err := db.ExecContext(ctx,
			`INSERT INTO syntrofic_tex.users (id, issuer, subject) VALUES ($1, 'multiuser-test', $1)`,
			users[i]); err != nil {
			t.Fatal(err)
		}
	}
	owner := users[0]
	t.Cleanup(func() {
		cleanCtx := context.Background()
		_, _ = db.ExecContext(cleanCtx, `DELETE FROM syntrofic_tex.projects WHERE owner_id = $1`, owner)
		for _, u := range users {
			_, _ = db.ExecContext(cleanCtx, `DELETE FROM syntrofic_tex.users WHERE id = $1`, u)
		}
	})

	projectService := projects.New(db)
	project, err := projectService.Create(ctx, owner, "Multi-user Optimization", "example")
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range users[1:] {
		if _, err := db.ExecContext(ctx,
			`INSERT INTO syntrofic_tex.project_members (project_id, user_id, role) VALUES ($1, $2, 'readAndWrite')`,
			project.ID, u); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err := projectService.Snapshot(ctx, owner, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	root := fileAt(snapshot, snapshot.RootDocumentPath)

	service, err := New(db, projectService)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	service.register(mux, func(r *http.Request) (string, bool) {
		id := r.Header.Get("X-Test-User")
		return id, id != ""
	})

	var calls atomic.Int32
	var lastAuxCount atomic.Int32
	var lastRevision atomic.Int64
	var firstBuildID atomic.Value
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	var lazyResolved atomic.Bool

	exec := streamingFakeExecutor{fn: func(execCtx context.Context, input Input) (Result, error) {
		n := calls.Add(1)
		lastAuxCount.Store(int32(len(input.AuxiliaryFiles)))
		lastRevision.Store(input.Snapshot.Revision)

		// Verify StreamingImageExecutor leaves image bytes nil until ResolveImage runs.
		frog := fileAt(input.Snapshot, "frog.jpg")
		if frog.Image == nil || frog.Content != nil || input.ResolveImage == nil {
			return Result{}, context.Canceled
		}
		imgBytes, err := input.ResolveImage(execCtx, frog)
		if err != nil || len(imgBytes) == 0 {
			return Result{}, err
		}
		lazyResolved.Store(true)

		if n == 1 {
			firstBuildID.Store(input.BuildID)
			startOnce.Do(func() { close(started) })
			<-release
		}
		return Result{
			Status: StatusSuccess,
			Files: map[string][]byte{
				"output.pdf": []byte("%PDF-1.7 multiuser\n"),
				"output.log": []byte("ok\n"),
			},
			AuxiliaryFiles: map[string][]byte{
				"output.aux": []byte("\\relax\n"),
			},
		}, nil
	}}

	workerCtx, stopWorker := context.WithCancel(ctx)
	workerDone := make(chan error, 1)
	go func() {
		workerDone <- service.RunWorker(workerCtx, exec, 2)
	}()

	compileHTTPFor := func(actor, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/project/"+project.ID+"/compile", strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("X-Test-User", actor)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}

	// 1. Concurrent stampede by 12 members on an uncached project compiles only once.
	const stampedeUsers = 12
	responses := make([]*httptest.ResponseRecorder, stampedeUsers)
	var wg sync.WaitGroup
	startGate := make(chan struct{})
	for i := 0; i < stampedeUsers; i++ {
		wg.Add(1)
		go func(idx int, actor string) {
			defer wg.Done()
			<-startGate
			responses[idx] = compileHTTPFor(actor, "{}")
		}(i, users[i])
	}
	close(startGate)
	awaitChannel(t, ctx, started)
	time.Sleep(120 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 sandbox compile for 12-user stampede, got %d", got)
	}
	if !lazyResolved.Load() {
		t.Fatal("expected StreamingImageExecutor to resolve image bytes via input.ResolveImage")
	}
	seenBuildIDs := make(map[string]bool)
	for i := 0; i < stampedeUsers; i++ {
		res := decodeResponse(t, responses[i])
		if res.Status != StatusSuccess || res.BuildID == "" {
			t.Fatalf("stampede user %d failed: %+v", i, res)
		}
		if seenBuildIDs[res.BuildID] {
			t.Fatalf("user %d shared donor build ID %s instead of owning cloned build", i, res.BuildID)
		}
		seenBuildIDs[res.BuildID] = true

		getReq := httptest.NewRequest(http.MethodGet, outputURL(project.ID, res.BuildID, "output.pdf"), nil).WithContext(ctx)
		getReq.Header.Set("X-Test-User", users[i])
		gw := httptest.NewRecorder()
		mux.ServeHTTP(gw, getReq)
		if gw.Code != http.StatusOK || gw.Body.String() != "%PDF-1.7 multiuser\n" {
			t.Fatalf("user %d PDF download failed: HTTP %d", i, gw.Code)
		}
	}

	// 2. Late collaborator hits cross-user cache without spawning another build.
	lateRes := decodeResponse(t, compileHTTPFor(users[memberCount], "{}"))
	if lateRes.Status != StatusSuccess || calls.Load() != 1 {
		t.Fatalf("expected cross-user cache hit with calls=1, got status=%s calls=%d", lateRes.Status, calls.Load())
	}

	// 3. Edit document: the stampede builder reuses own warm auxiliaries; another collaborator stays isolated.
	var firstUser string
	if err := db.QueryRowContext(ctx,
		`SELECT user_id FROM syntrofic_tex.compile_builds WHERE id = $1`, firstBuildID.Load().(string)).Scan(&firstUser); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE syntrofic_tex.project_entries SET body = 'edited body', version = version + 1 WHERE project_id = $1 AND id = $2`,
		project.ID, root.ID); err != nil {
		t.Fatal(err)
	}
	ownerWarm := decodeResponse(t, compileHTTPFor(firstUser, "{}"))
	if ownerWarm.Status != StatusSuccess || calls.Load() != 2 {
		t.Fatalf("expected second compile after edit, got status=%s calls=%d", ownerWarm.Status, calls.Load())
	}
	if lastAuxCount.Load() == 0 {
		t.Fatal("expected incremental compile to reuse the builder's own auxiliary files")
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE syntrofic_tex.project_entries SET body = 'edited body 2', version = version + 1 WHERE project_id = $1 AND id = $2`,
		project.ID, root.ID); err != nil {
		t.Fatal(err)
	}
	collabFresh := decodeResponse(t, compileHTTPFor(users[memberCount], "{}"))
	if collabFresh.Status != StatusSuccess || calls.Load() != 3 {
		t.Fatalf("expected third compile as collaborator, got status=%s calls=%d", collabFresh.Status, calls.Load())
	}
	if lastAuxCount.Load() != 0 {
		t.Fatal("collaborator must not inherit another user's mutable auxiliary files")
	}

	stopWorker()
	if err := awaitChannel(t, ctx, workerDone); err != nil {
		t.Fatal(err)
	}

	// 4. Unstarted queued build replaces snapshot in place before worker picks it up.
	snap1, err := projectService.SnapshotForCompile(ctx, owner, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	input1, err := prepareInput(snap1, compileRequest{})
	if err != nil {
		t.Fatal(err)
	}
	queuedID1, err := service.submit(ctx, owner, input1, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE syntrofic_tex.project_entries SET body = 'newer queued edit', version = version + 1 WHERE project_id = $1 AND id = $2`,
		project.ID, root.ID); err != nil {
		t.Fatal(err)
	}
	snap2, err := projectService.SnapshotForCompile(ctx, owner, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	input2, err := prepareInput(snap2, compileRequest{})
	if err != nil {
		t.Fatal(err)
	}
	queuedID2, err := service.submit(ctx, owner, input2, false)
	if err != nil {
		t.Fatal(err)
	}
	if queuedID1 != queuedID2 {
		t.Fatalf("expected queued build %s to be replaced in-place, got %s", queuedID1, queuedID2)
	}

	worker2Ctx, stopWorker2 := context.WithCancel(ctx)
	worker2Done := make(chan error, 1)
	go func() {
		worker2Done <- service.RunWorker(worker2Ctx, exec, 1)
	}()
	doneBuild, err := service.wait(ctx, owner, project.ID, queuedID2)
	if err != nil || doneBuild.Status != StatusSuccess {
		t.Fatalf("replaced queued build failed: %+v, %v", doneBuild, err)
	}
	if calls.Load() != 4 || lastRevision.Load() != snap2.Revision {
		t.Fatalf("expected single worker execution at rev %d, got calls=%d rev=%d", snap2.Revision, calls.Load(), lastRevision.Load())
	}
	stopWorker2()
	if err := awaitChannel(t, ctx, worker2Done); err != nil {
		t.Fatal(err)
	}
}
