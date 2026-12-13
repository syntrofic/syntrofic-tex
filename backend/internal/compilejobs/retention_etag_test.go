package compilejobs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestIfNoneMatchMatches(t *testing.T) {
	const target = `"deadbeef"`
	cases := []struct {
		header string
		want   bool
	}{
		{"", false},
		{`"deadbeef"`, true},
		{`W/"deadbeef"`, true},
		{`"other", W/"deadbeef", "more"`, true},
		{"*", true},
		{`"other", *`, true},
		{`"deadbee"`, false},
		{`deadbeef`, false},
		{`"unterminated`, false},
	}
	for _, tc := range cases {
		if got := ifNoneMatchMatches(tc.header, target); got != tc.want {
			t.Errorf("ifNoneMatchMatches(%q, %q) = %v, want %v", tc.header, target, got, tc.want)
		}
	}
}

func TestBuildRetentionAndNotModifiedHTTPWithPostgres(t *testing.T) {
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
	rand.Read(raw[:])
	userID := hex.EncodeToString(raw[:])
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users (id, issuer, subject) VALUES ($1, 'retention-test', $1)`, userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		_, _ = db.ExecContext(cleanupCtx, `DELETE FROM syntrofic_tex.projects WHERE owner_id = $1`, userID)
		_, _ = db.ExecContext(cleanupCtx, `DELETE FROM syntrofic_tex.users WHERE id = $1`, userID)
	})

	projectService := projects.New(db)
	project, err := projectService.Create(ctx, userID, "Retention and ETag", "blank")
	if err != nil {
		t.Fatal(err)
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

	var nextStatus atomic.Value
	nextStatus.Store(StatusSuccess)
	var seq atomic.Int32
	workerCtx, stopWorker := context.WithCancel(ctx)
	workerDone := make(chan error, 1)
	go func() {
		workerDone <- service.RunWorker(workerCtx, fakeExecutor(func(context.Context, Input) (Result, error) {
			status := nextStatus.Load().(string)
			n := seq.Add(1)
			if status != StatusSuccess {
				return Result{Status: status, Files: map[string][]byte{
					"output.log": []byte("error log #" + strconv.Itoa(int(n))),
				}}, nil
			}
			return Result{Status: StatusSuccess, Files: map[string][]byte{
				"output.pdf": []byte("%PDF-1.7\nfixture #" + strconv.Itoa(int(n))),
				"output.log": []byte("log #" + strconv.Itoa(int(n))),
			}}, nil
		}), 1)
	}()
	t.Cleanup(func() {
		stopWorker()
		select {
		case <-workerDone:
		case <-time.After(5 * time.Second):
		}
	})

	doCompile := func(compileType string) response {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/project/"+project.ID+"/compile", strings.NewReader(`{"compileType":"`+compileType+`"}`)).WithContext(ctx)
		req.Header.Set("X-Test-User", userID)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return decodeResponse(t, w)
	}
	doArtifact := func(method, url, ifNoneMatch string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, url, nil).WithContext(ctx)
		req.Header.Set("X-Test-User", userID)
		if ifNoneMatch != "" {
			req.Header.Set("If-None-Match", ifNoneMatch)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}

	var builds []response
	for i := range 5 {
		if _, err := db.ExecContext(ctx, `
			UPDATE syntrofic_tex.project_entries
			   SET body = $2, version = version + 1
			 WHERE project_id = $1 AND kind = 'doc'`,
			project.ID, `\documentclass{article}\begin{document}Build `+strconv.Itoa(i)+`\end{document}`); err != nil {
			t.Fatal(err)
		}
		res := doCompile("full")
		if res.Status != StatusSuccess {
			t.Fatalf("compile status = %q", res.Status)
		}
		builds = append(builds, res)
	}

	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM syntrofic_tex.compile_builds WHERE project_id = $1 AND user_id = $2`, project.ID, userID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 3 {
		t.Fatalf("compile_builds retained count = %d, want 3", count)
	}

	// Verify 304 Not Modified and HEAD on the latest output.pdf.
	latest := builds[len(builds)-1]
	pdfURL := outputURL(project.ID, latest.BuildID, "output.pdf")
	fullResp := doArtifact(http.MethodGet, pdfURL, "")
	if fullResp.Code != http.StatusOK {
		t.Fatalf("GET output.pdf status = %d", fullResp.Code)
	}
	etag := fullResp.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag on output.pdf")
	}
	if notMod := doArtifact(http.MethodGet, pdfURL, etag); notMod.Code != http.StatusNotModified || notMod.Body.Len() != 0 {
		t.Fatalf("GET If-None-Match=%s got code=%d bodyLen=%d", etag, notMod.Code, notMod.Body.Len())
	}
	if weakNotMod := doArtifact(http.MethodGet, pdfURL, `"stale", W/`+etag); weakNotMod.Code != http.StatusNotModified || weakNotMod.Body.Len() != 0 {
		t.Fatalf("GET weak If-None-Match got code=%d bodyLen=%d", weakNotMod.Code, weakNotMod.Body.Len())
	}
	if headResp := doArtifact(http.MethodHead, pdfURL, ""); headResp.Code != http.StatusOK || headResp.Body.Len() != 0 || headResp.Header().Get("Content-Length") != strconv.Itoa(fullResp.Body.Len()) || headResp.Header().Get("ETag") != etag {
		t.Fatalf("HEAD output.pdf got code=%d bodyLen=%d len=%q wantLen=%d etag=%q", headResp.Code, headResp.Body.Len(), headResp.Header().Get("Content-Length"), fullResp.Body.Len(), headResp.Header().Get("ETag"))
	}

	// Run 3 failed compiles on distinct revisions; the prior latest successful build must remain intact alongside the 3 failures (4 rows total).
	nextStatus.Store(StatusFailure)
	for i := range 3 {
		if _, err := db.ExecContext(ctx, `
			UPDATE syntrofic_tex.project_entries
			   SET body = $2, version = version + 1
			 WHERE project_id = $1 AND kind = 'doc'`,
			project.ID, `\documentclass{article}\begin{document}Fail `+strconv.Itoa(i)+`\end{document}`); err != nil {
			t.Fatal(err)
		}
		if res := doCompile("full"); res.Status != StatusFailure {
			t.Fatalf("failure compile status = %q", res.Status)
		}
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM syntrofic_tex.compile_builds WHERE project_id = $1 AND user_id = $2`, project.ID, userID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 4 {
		t.Fatalf("compile_builds after 3 failures count = %d, want 4 (3 latest + 1 latest success)", count)
	}
	if prevPDF := doArtifact(http.MethodGet, pdfURL, ""); prevPDF.Code != http.StatusOK {
		t.Fatalf("previous successful PDF after failures got code=%d, want 200", prevPDF.Code)
	}

	// Next successful build supersedes the old success row and brings count back to 3.
	nextStatus.Store(StatusSuccess)
	if _, err := db.ExecContext(ctx, `
		UPDATE syntrofic_tex.project_entries
		   SET body = $2, version = version + 1
		 WHERE project_id = $1 AND kind = 'doc'`,
		project.ID, `\documentclass{article}\begin{document}Recovered\end{document}`); err != nil {
		t.Fatal(err)
	}
	if res := doCompile("full"); res.Status != StatusSuccess {
		t.Fatalf("recovery compile status = %q", res.Status)
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM syntrofic_tex.compile_builds WHERE project_id = $1 AND user_id = $2`, project.ID, userID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 3 {
		t.Fatalf("compile_builds after recovery success count = %d, want 3", count)
	}
}
