package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestProductAnonymousProjectSharing(t *testing.T) {
	dsn, chrome := os.Getenv("SYNTROFIC_TEX_TEST_GUEST_DATABASE_URL"), os.Getenv("SYNTROFIC_TEX_CHROME")
	if dsn == "" || chrome == "" || os.Getenv("SYNTROFIC_TEX_FRONTEND_DIR") == "" {
		t.Skip("set the local guest database, Chrome and frontend artifacts to verify original guest routes")
	}
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 75*time.Second)
	defer cancel()
	if err := postgres.Migrate(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if err := compilejobs.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	configureProductTestOIDC(t)
	var sharingKey [32]byte
	rand.Read(sharingKey[:])
	t.Setenv("SYNTROFIC_TEX_SHARING_KEY", base64.RawURLEncoding.EncodeToString(sharingKey[:]))
	t.Setenv("SYNTROFIC_TEX_ALLOW_ANONYMOUS_READ_AND_WRITE_SHARING", "true")
	handler, err := newProduct(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeProduct(handler) })
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	owner := createProductTestUser(t, db, "Guest test owner")
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, owner.id)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id=$1`, owner.id)
	})
	projects := projects.New(db)
	create := func(name string) (string, string) {
		t.Helper()
		project, err := projects.Create(ctx, owner.id, name, "blank")
		if err != nil {
			t.Fatal(err)
		}
		view, err := projects.OpenProject(ctx, owner.id, project.ID)
		if err != nil || view.RootDocID == nil {
			t.Fatalf("guest test root: %v", err)
		}
		path := "/project/" + project.ID
		return path, path + "/doc/" + *view.RootDocID + "/download"
	}
	modern, modernDoc := create("Modern anonymous project")
	legacy, legacyDoc := create("Legacy anonymous project")
	request := func(method, path, body string, status int) []byte {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.AddCookie(&http.Cookie{Name: "syntrofic_tex_session", Value: owner.session})
		r.Header.Set("X-CSRF-Token", owner.csrf)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s status %d, want %d", method, path, w.Code, status)
		}
		return w.Body.Bytes()
	}
	var modernToken struct{ Token string }
	if err := json.Unmarshal(request("POST", modern+"/sharing-link", `{"privileges":"readAndWrite"}`, 200), &modernToken); err != nil {
		t.Fatal(err)
	}
	request("POST", legacy+"/settings/admin", `{"publicAccessLevel":"tokenBased"}`, 204)
	var legacyTokens struct{ ReadOnly, ReadAndWrite string }
	if err := json.Unmarshal(request("GET", legacy+"/tokens", "", 200), &legacyTokens); err != nil {
		t.Fatal(err)
	}
	compiler, err := compilejobs.New(db, projects)
	if err != nil {
		t.Fatal(err)
	}
	workerContext, stop := context.WithCancel(ctx)
	worker := make(chan error, 1)
	go func() { worker <- compiler.RunWorker(workerContext, guestFixtureCompiler{}, 1) }()
	defer func() {
		stop()
		if err := <-worker; err != nil && ctx.Err() == nil {
			t.Error(err)
		}
	}()
	repo, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := json.Marshal(map[string]string{
		"modernProject": modern, "modernDoc": modernDoc, "modernLink": modern + "/share#" + modernToken.Token,
		"legacyProject": legacy, "legacyDoc": legacyDoc, "legacyReadLink": "/read/" + legacyTokens.ReadOnly,
		"legacyEditLink": "/" + legacyTokens.ReadAndWrite,
	})
	if err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(ctx, "node", filepath.Join(repo, "backend", "frontend", "test-guest.cjs"),
		filepath.Join(repo, "prototypes", "collaboration", "node_modules", "playwright-core"), chrome, server.URL, string(fixture))
	command.Env = append(os.Environ(), "SYNTROFIC_TEX_BROWSER_TEST_SESSION="+owner.session, "SYNTROFIC_TEX_BROWSER_TEST_CSRF="+owner.csrf)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("original anonymous sharing browser test: %v\n%s", err, output)
	}
}

type guestFixtureCompiler struct{}

func (guestFixtureCompiler) Compile(context.Context, compilejobs.Input) (compilejobs.Result, error) {
	var pdf bytes.Buffer
	pdf.WriteString("%PDF-1.4\n")
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 144 144] /Resources << >> >>",
	}
	offsets := make([]int, 0, len(objects))
	for index, object := range objects {
		offsets = append(offsets, pdf.Len())
		fmt.Fprintf(&pdf, "%d 0 obj\n%s\nendobj\n", index+1, object)
	}
	xref := pdf.Len()
	fmt.Fprintf(&pdf, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, offset := range offsets {
		fmt.Fprintf(&pdf, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&pdf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)
	return compilejobs.Result{Status: compilejobs.StatusSuccess, Files: map[string][]byte{"output.pdf": pdf.Bytes()}}, nil
}
