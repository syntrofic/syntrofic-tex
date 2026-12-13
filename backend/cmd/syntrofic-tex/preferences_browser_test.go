package main

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestProductPersonalPreferences(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_PREFERENCES_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_PREFERENCES_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	if err := postgres.Migrate(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if err := compilejobs.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	configureProductTestOIDC(t)
	handler, err := newProduct(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProduct(handler)

	owner := createProductTestUser(t, db, "Preferences")
	secondSession := createProductTestSession(t, db, owner.id)
	other := createProductTestUser(t, db, "Other")
	defer func() {
		_, _ = db.Exec("DELETE FROM syntrofic_tex.projects WHERE owner_id IN ($1,$2)", owner.id, other.id)
		_, _ = db.Exec("DELETE FROM syntrofic_tex.users WHERE id IN ($1,$2)", owner.id, other.id)
	}()

	request := func(user productTestUser, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if user.session != "" {
			req.AddCookie(&http.Cookie{Name: "syntrofic_tex_session", Value: user.session})
			req.Header.Set("X-CSRF-Token", user.csrf)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		return response
	}
	wantStatus := func(response *httptest.ResponseRecorder, want int) string {
		t.Helper()
		if response.Code != want {
			t.Fatalf("status %d, want %d: %s", response.Code, want, response.Body)
		}
		return response.Body.String()
	}
	post := func(user productTestUser, path, body string, want int) {
		t.Helper()
		wantStatus(request(user, http.MethodPost, path, body), want)
	}
	post(productTestUser{}, "/user/settings", `{"fontSize":18}`, 401)
	post(productTestUser{session: owner.session}, "/user/settings", `{"fontSize":18}`, 403)
	post(owner, "/user/settings", `{"first_name":"replacement"}`, 403)
	post(owner, "/user/settings", `{"locale":"../en"}`, 400)
	post(owner, "/user/settings", `{"fontSize":"18"}`, 400)
	post(owner, "/user/settings", `{"fontSize":18,"overallTheme":"","locale":"en","spellCheckLanguage":"de","syntaxValidation":false}`, 200)

	parallel := make(chan *httptest.ResponseRecorder, 2)
	go func() {
		parallel <- request(owner, http.MethodPost, "/user/settings", `{"mode":"vim","zotero":{"enabled":true}}`)
	}()
	go func() {
		parallel <- request(secondSession, http.MethodPost, "/user/settings", `{"fontFamily":"monaco","zotero":{"groups":[{"id":"examples"}]}}`)
	}()
	for range 2 {
		wantStatus(<-parallel, 200)
	}

	const word = "syntroficzxc"
	post(owner, "/spelling/learn", `{"word":"`+word+`"}`, 204)
	post(secondSession, "/spelling/learn", `{"word":"`+word+`"}`, 204)
	post(owner, "/spelling/learn", `{"word":"测试词"}`, 204)
	post(secondSession, "/spelling/unlearn", `{"word":"测试词"}`, 204)
	post(owner, "/spelling/unlearn", `{"word":""}`, 400)

	stored, err := iam.NewPreferencesService(db).Load(ctx, owner.id)
	if err != nil {
		t.Fatal(err)
	}
	if string(stored.Settings["fontSize"]) != "18" ||
		string(stored.Settings["mode"]) != `"vim"` ||
		string(stored.Settings["fontFamily"]) != `"monaco"` ||
		!strings.Contains(string(stored.Settings["zotero"]), "examples") ||
		!strings.Contains(string(stored.Settings["zotero"]), "enabled") ||
		stored.Locale != "en" || stored.InitialTheme() != "dark" ||
		len(stored.LearnedWords) != 1 || stored.LearnedWords[0] != word {
		t.Fatalf("unexpected persisted preferences: %+v", stored)
	}
	isolated, err := iam.NewPreferencesService(db).Load(ctx, other.id)
	if err != nil || isolated.InitialTheme() != "system" || len(isolated.LearnedWords) != 0 {
		t.Fatalf("other account inherited preferences: %+v, %v", isolated, err)
	}

	projectService := projects.New(db)
	project, err := projectService.Create(ctx, owner.id, "Preferences test project", "")
	if err != nil {
		t.Fatal(err)
	}
	view, err := projectService.OpenProject(ctx, owner.id, project.ID)
	if err != nil || view.SpellCheckLanguage != "de" {
		t.Fatalf("new project did not inherit spelling language: %q, %v", view.SpellCheckLanguage, err)
	}

	chrome := os.Getenv("SYNTROFIC_TEX_CHROME")
	if chrome == "" || os.Getenv("SYNTROFIC_TEX_FRONTEND_DIR") == "" {
		return
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	browser := exec.CommandContext(ctx, "node",
		filepath.Join(root, "backend", "frontend", "test-iam.cjs"),
		filepath.Join(root, "prototypes", "collaboration", "node_modules", "playwright-core"),
		chrome, server.URL, project.ID, word)
	browser.Env = append(os.Environ(),
		"SYNTROFIC_TEX_PREFERENCES_BROWSER_OWNER="+owner.session,
		"SYNTROFIC_TEX_PREFERENCES_BROWSER_SECOND="+secondSession.session,
		"SYNTROFIC_TEX_PREFERENCES_BROWSER_OTHER="+other.session)
	if output, err := browser.CombinedOutput(); err != nil {
		t.Fatalf("original personal preferences flow failed: %v\n%s", err, output)
	}
}
