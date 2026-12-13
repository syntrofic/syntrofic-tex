package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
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

func TestProductOpenInOverleaf(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_TEST_OPEN_IN_DATABASE_URL")
	if dsn == "" {
		t.Skip("set the disposable PostgreSQL for Open in Overleaf")
	}
	ctx, stop := context.WithTimeout(t.Context(), 70*time.Second)
	defer stop()
	configureProductTestOIDC(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db, err := postgres.Open(dsn)
	check(err)
	defer db.Close()
	check(postgres.Migrate(ctx, db, slog.New(slog.DiscardHandler)))
	check(compilejobs.Migrate(ctx, db))
	owner := createProductTestUser(t, db, "Prefilled project browser owner")
	defer func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, owner.id)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id=$1`, owner.id)
	}()
	server := httptest.NewUnstartedServer(nil)
	defer server.Close()
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/source.tex":
			_, _ = io.WriteString(w, "Original loopback source")
		case "/notes.txt":
			_, _ = io.WriteString(w, "This is the supporting file")
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	fetch := func(ctx context.Context, target string, max int64) ([]byte, error) {
		if target != remote.URL+"/source.tex" && target != remote.URL+"/notes.txt" {
			return nil, errors.New("the test downloads only its loopback fixture")
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, err
		}
		response, err := remote.Client().Do(request)
		if err != nil {
			return nil, err
		}
		defer response.Body.Close()
		return io.ReadAll(io.LimitReader(response.Body, max+1))
	}
	origin := "http://" + server.Listener.Addr().String()
	t.Setenv("SYNTROFIC_TEX_PUBLIC_URL", origin)
	product, err := newProductWithClients(ctx, db, productIntegrationClients{openInFetch: fetch})
	check(err)
	defer closeProduct(product)
	server.Config.Handler = product
	server.Start()
	defer server.Close()
	defer stop()

	call := func(method, path string, form url.Values, signIn bool, fromOrigin string, status int) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, origin+path, strings.NewReader(form.Encode()))
		if method == http.MethodPost {
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if signIn {
			request.AddCookie(&http.Cookie{Name: "syntrofic_tex_session", Value: owner.session})
		}
		request.Header.Set("Origin", fromOrigin)
		response := httptest.NewRecorder()
		product.ServeHTTP(response, request)
		if response.Code != status {
			t.Fatalf("%s Open in Overleaf request got %d, expected %d", method, response.Code, status)
		}
		return response
	}
	service := projects.New(db)
	openProject := func(response *httptest.ResponseRecorder) projects.ProjectView {
		t.Helper()
		id, ok := strings.CutPrefix(response.Header().Get("Location"), "/project/")
		if !ok || len(id) != 24 {
			t.Fatal("prefilled project did not redirect to its editor")
		}
		project, err := service.OpenProject(ctx, owner.id, id)
		check(err)
		return project
	}

	call(http.MethodHead, "/docs?snip=must-not-be-created", nil, true, "", http.StatusMethodNotAllowed)
	post := call(http.MethodPost, "/docs?engine=xelatex", url.Values{
		"name": {"My prefilled project"}, "encoded_snip": {"A%2BB%20%E4%B8%AD"},
	}, true, origin, http.StatusSeeOther)
	p := openProject(post)
	if p.Compiler != "xelatex" || p.Name != "My prefilled project" || p.RootDocID == nil {
		t.Fatal("same-origin post lost project title, root document, or compiler")
	}
	doc, err := service.ReadDocument(ctx, owner.id, p.ID, *p.RootDocID)
	check(err)
	if !strings.Contains(doc.Content, "\\documentclass[12pt]{article}") || !strings.Contains(doc.Content, "A+B 中") {
		t.Fatal("URL-encoded snippet lost content or wrapper")
	}
	var zipBuffer bytes.Buffer
	writer := zip.NewWriter(&zipBuffer)
	for path, content := range map[string]string{
		"main.tex":       "\\documentclass{article}\n\\title{Archive inferred title}",
		"sections/s.tex": "Selected nested root",
		"raw.dat":        "\x00\x01raw data",
	} {
		entry, err := writer.Create(path)
		check(err)
		_, err = io.WriteString(entry, content)
		check(err)
	}
	check(writer.Close())
	archiveQuery := url.Values{
		"zip_uri":       {"data:application/zip;base64," + base64.StdEncoding.EncodeToString(zipBuffer.Bytes())},
		"main_document": {"'/sections/s.tex'"}, "engine": {"latex_dvipdf"},
		"project_name": {"Explicit archive title"},
	}
	p = openProject(call(http.MethodGet, "/docs?"+archiveQuery.Encode(), nil, true, "", http.StatusSeeOther))
	if p.Compiler != "latex" || p.Name != "Explicit archive title" || p.RootDocID == nil {
		t.Fatal("archive import failed to preserve explicit metadata settings")
	}
	doc, err = service.ReadDocument(ctx, owner.id, p.ID, *p.RootDocID)
	check(err)
	if doc.Name != "s.tex" || doc.Content != "Selected nested root" {
		t.Fatal("main_document did not select the imported nested source")
	}
	more := url.Values{"snip_uri[]": {remote.URL + "/source.tex", remote.URL + "/notes.txt"},
		"snip_name[]": {"renamed.tex", "other.txt"}, "main_document": {"renamed.tex"}}
	p = openProject(call(http.MethodGet, "/docs?"+more.Encode(), nil, true, "", http.StatusSeeOther))
	if p.RootDocID == nil {
		t.Fatal("explicitly named remote sources have no main document")
	}
	doc, err = service.ReadDocument(ctx, owner.id, p.ID, *p.RootDocID)
	check(err)
	if doc.Name != "renamed.tex" || doc.Content != "Original loopback source" || len(p.RootFolder[0].Docs) != 2 {
		t.Fatal("array form did not import both remote files under the explicit names")
	}
	countProjects := func() int {
		t.Helper()
		var count int
		check(db.QueryRowContext(ctx, "SELECT count(*) FROM syntrofic_tex.projects WHERE owner_id=$1", owner.id).Scan(&count))
		return count
	}
	before := countProjects()
	post = call(http.MethodPost, "/docs", url.Values{"snip": {"signed-out continuation secret"}}, false, "https://example.test", http.StatusSeeOther)
	resume := post.Header().Get("Location")
	if !strings.HasPrefix(resume, "/docs?resume=") || strings.Contains(resume, "continuation") {
		t.Fatal("signed-out cross-origin POST did not discard the body from its redirect")
	}
	anonymous := call(http.MethodGet, resume, nil, false, "", http.StatusSeeOther)
	loginTarget, err := url.Parse(anonymous.Header().Get("Location"))
	check(err)
	if loginTarget.Path != "/login" || loginTarget.Query().Get("redir") != resume {
		t.Fatal("Casdoor login redirection lost one-use continuation")
	}
	call(http.MethodPost, resume, url.Values{"_csrf": {owner.csrf}}, true, "https://example.test", http.StatusForbidden)
	call(http.MethodPost, resume, url.Values{"_csrf": {"wrong"}}, true, origin, http.StatusForbidden)
	if countProjects() != before {
		t.Fatal("external POST created a project before same-origin confirmation")
	}
	call(http.MethodGet, resume, nil, true, "", http.StatusOK)
	if countProjects() != before {
		t.Fatal("confirmation preview created a project")
	}
	p = openProject(call(http.MethodPost, resume, url.Values{"_csrf": {owner.csrf}}, true, origin, http.StatusSeeOther))
	doc, err = service.ReadDocument(ctx, owner.id, p.ID, *p.RootDocID)
	check(err)
	if !strings.Contains(doc.Content, "signed-out continuation secret") {
		t.Fatal("resuming submission lost original source")
	}
	call(http.MethodGet, resume, nil, true, "", http.StatusUnprocessableEntity)
	call(http.MethodPost, "/project/new", url.Values{}, true, origin, http.StatusForbidden)

	chrome := os.Getenv("SYNTROFIC_TEX_CHROME")
	if chrome == "" || os.Getenv("SYNTROFIC_TEX_FRONTEND_DIR") == "" {
		return
	}
	testOpenInBrowser(t, ctx, chrome, origin, owner.session)
}

func testOpenInBrowser(t *testing.T, ctx context.Context, chrome, origin, session string) {
	t.Helper()
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><form action="`+template.HTMLEscapeString(origin)+`/docs" method="post">
			<input name="snip" value="Safe cross-origin browser example">
			<input name="name" value="Cross-origin browser project">
			<button type="submit">Import from another site</button></form>`)
	}))
	defer external.Close()
	repo, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	browser := exec.CommandContext(ctx, "node", filepath.Join(repo, "backend", "frontend", "test-open-in-overleaf.cjs"),
		filepath.Join(repo, "prototypes", "collaboration", "node_modules", "playwright-core"), chrome, origin, external.URL)
	browser.Env = append(os.Environ(), "SYNTROFIC_TEX_OPEN_IN_BROWSER_SESSION="+session)
	if output, err := browser.CombinedOutput(); err != nil {
		t.Fatalf("original Open in Overleaf Chrome test: %v\n%s", err, output)
	}
}
