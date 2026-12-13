package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestProductGiteaInOriginalBrowser(t *testing.T) {
	dsn, chrome := os.Getenv("SYNTROFIC_TEX_TEST_GITEA_BROWSER_DATABASE_URL"), os.Getenv("SYNTROFIC_TEX_CHROME")
	fixtureURL, token := os.Getenv("SYNTROFIC_TEX_REMOTE_SYNC_TEST_GITEA_URL"), os.Getenv("SYNTROFIC_TEX_REMOTE_SYNC_TEST_GITEA_TOKEN")
	fixtureLogin, password := os.Getenv("SYNTROFIC_TEX_TEST_GITEA_USERNAME"), os.Getenv("SYNTROFIC_TEX_TEST_GITEA_PASSWORD")
	if dsn == "" || chrome == "" || fixtureURL == "" || token == "" || fixtureLogin == "" || password == "" || os.Getenv("SYNTROFIC_TEX_FRONTEND_DIR") == "" {
		t.Skip("set the disposable Gitea and PostgreSQL, browser and frontend settings")
	}
	fixture, err := url.Parse(fixtureURL)
	if err != nil || fixture.Scheme != "http" || !net.ParseIP(fixture.Hostname()).IsLoopback() || fixture.User != nil {
		t.Fatal("Gitea browser fixture must use an HTTP loopback origin")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
	defer cancel()
	configureProductTestOIDC(t)
	t.Setenv("SYNTROFIC_TEX_ENABLE_GIT_BRIDGE", "false")
	t.Setenv("SYNTROFIC_TEX_GITEA_SYNC_WEB_URL", fixtureURL)
	t.Setenv("SYNTROFIC_TEX_GITEA_SYNC_API_URL", fixture.JoinPath("api", "v1").String())
	t.Setenv("SYNTROFIC_TEX_REMOTE_GIT_DIR", t.TempDir())
	t.Setenv("SYNTROFIC_TEX_REMOTE_GIT_KEY", base64.RawURLEncoding.EncodeToString(make([]byte, 32)))
	server := httptest.NewUnstartedServer(nil)
	defer server.Close()
	origin := "http://" + server.Listener.Addr().String()
	t.Setenv("SYNTROFIC_TEX_PUBLIC_URL", origin)
	var app struct {
		ID       int    `json:"id"`
		ClientID string `json:"client_id"`
		Secret   string `json:"client_secret"`
	}
	name := fmt.Sprintf("syntrofic-test-%d", time.Now().UnixNano())
	appPath := "/api/v1/user/applications/oauth2"
	if err := giteaFixtureAPI(ctx, fixtureURL, token, http.MethodPost, appPath,
		map[string]any{"name": name, "confidential_client": true, "redirect_uris": []string{origin + "/user/gitea-sync/oauth2/callback"}}, &app); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = giteaFixtureAPI(cleanup, fixtureURL, token, http.MethodDelete, fmt.Sprintf("%s/%d", appPath, app.ID), nil, nil)
		_ = giteaFixtureAPI(cleanup, fixtureURL, token, http.MethodDelete, "/api/v1/repos/"+fixtureLogin+"/"+name, nil, nil)
	}()
	if app.ClientID == "" || app.Secret == "" {
		t.Fatal("local OAuth app did not return its credentials")
	}
	t.Setenv("SYNTROFIC_TEX_GITEA_SYNC_CLIENT_ID", app.ClientID)
	t.Setenv("SYNTROFIC_TEX_GITEA_SYNC_CLIENT_SECRET", app.Secret)
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := postgres.Migrate(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if err := compilejobs.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	owner := createProductTestUser(t, db, "Gitea browser project owner")
	defer func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, owner.id)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id=$1`, owner.id)
	}()
	project, err := projects.New(db).Create(ctx, owner.id, "Gitea browser project", "blank")
	if err != nil {
		t.Fatal(err)
	}
	handler, err := newProduct(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProduct(handler)
	server.Config.Handler = handler
	server.Start()
	defer server.Close()
	repo, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	browser := exec.CommandContext(ctx, "node", filepath.Join(repo, "backend", "frontend", "test-gitea.cjs"),
		filepath.Join(repo, "prototypes", "collaboration", "node_modules", "playwright-core"), chrome, server.URL, project.ID, fixtureURL, name)
	browser.Env = append(os.Environ(), "SYNTROFIC_TEX_GITEA_TEST_SESSION="+owner.session)
	if result, err := browser.CombinedOutput(); err != nil {
		t.Fatalf("original Gitea browser workflow: %v\n%s", err, result)
	}
	var remote struct {
		Private bool `json:"private"`
		Empty   bool `json:"empty"`
	}
	if err := giteaFixtureAPI(ctx, fixtureURL, token, http.MethodGet, "/api/v1/repos/"+fixtureLogin+"/"+name, nil, &remote); err != nil {
		t.Fatal(err)
	}
	if !remote.Private || remote.Empty {
		t.Fatal("original exporter did not create a populated private repository")
	}
}

func giteaFixtureAPI(ctx context.Context, origin, token, method, path string, value, dest any) error {
	var body io.Reader
	if value != nil {
		data, err := json.Marshal(value)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, origin+path, body)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("local Gitea API %s %s returned %d", method, path, response.StatusCode)
	}
	if dest == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(dest)
}
