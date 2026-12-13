package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestProductDropboxInOriginalBrowser(t *testing.T) {
	dsn, chrome := os.Getenv("SYNTROFIC_TEX_TEST_DROPBOX_BROWSER_DATABASE_URL"), os.Getenv("SYNTROFIC_TEX_CHROME")
	if dsn == "" || chrome == "" || os.Getenv("SYNTROFIC_TEX_FRONTEND_DIR") == "" {
		t.Skip("set the local Dropbox browser database, Chrome and frontend artifacts")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 70*time.Second)
	defer cancel()
	configureProductTestOIDC(t)
	t.Setenv("SYNTROFIC_TEX_ENABLE_GIT_BRIDGE", "false")
	t.Setenv("SYNTROFIC_TEX_DROPBOX_APP_KEY", "local-dropbox-app")
	t.Setenv("SYNTROFIC_TEX_DROPBOX_APP_SECRET", "local-dropbox-fixture")
	t.Setenv("SYNTROFIC_TEX_DROPBOX_APP_NAME", "Fixture Dropbox App")
	t.Setenv("SYNTROFIC_TEX_DROPBOX_ENCRYPTION_KEY", base64.RawURLEncoding.EncodeToString(make([]byte, 32)))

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
	owner := createProductTestUser(t, db, "Dropbox browser owner")
	defer func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, owner.id)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id=$1`, owner.id)
	}()
	project, err := projects.New(db).Create(ctx, owner.id, "Dropbox browser paper", "blank")
	if err != nil {
		t.Fatal(err)
	}
	provider := &browserDropboxProvider{}
	remote := httptest.NewServer(provider)
	defer remote.Close()
	origin, err := url.Parse(remote.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: localDropboxTransport{origin: origin, transport: remote.Client().Transport}}
	server := httptest.NewUnstartedServer(nil)
	defer server.Close()
	t.Setenv("SYNTROFIC_TEX_PUBLIC_URL", "http://"+server.Listener.Addr().String())
	handler, err := newProductWithClients(ctx, db, productIntegrationClients{dropbox: client})
	if err != nil {
		t.Fatal(err)
	}
	defer closeProduct(handler)
	server.Config.Handler = handler
	server.Start()
	defer server.Close()
	defer cancel()
	repo, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	browser := exec.CommandContext(ctx, "node", filepath.Join(repo, "backend", "frontend", "test-dropbox.cjs"),
		filepath.Join(repo, "prototypes", "collaboration", "node_modules", "playwright-core"), chrome, server.URL, project.ID)
	browser.Env = append(os.Environ(), "SYNTROFIC_TEX_DROPBOX_TEST_SESSION="+owner.session)
	if output, err := browser.CombinedOutput(); err != nil {
		t.Fatalf("original Dropbox browser test: %v\n%s", err, output)
	}
	if !provider.uploaded.Load() || !provider.revoked.Load() {
		t.Fatal("original browser flow did not export project files and revoke the grant")
	}
}

type localDropboxTransport struct {
	origin    *url.URL
	transport http.RoundTripper
}

func (t localDropboxTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	// Only the fixture is contacted. Preserve official paths, headers and
	// request bodies for validation.
	if request.URL.Host != "api.dropboxapi.com" && request.URL.Host != "content.dropboxapi.com" {
		return nil, &url.Error{Op: "Dropbox fixture", Err: context.Canceled}
	}
	clone := request.Clone(request.Context())
	clone.URL.Scheme, clone.URL.Host, clone.Host = t.origin.Scheme, t.origin.Host, t.origin.Host
	return t.transport.RoundTrip(clone)
}

type browserDropboxProvider struct {
	created, uploaded, revoked atomic.Bool
	file                       atomic.Value
}

func (p *browserDropboxProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	folder := map[string]string{".tag": "folder", "id": "id:fixture-browser", "name": "Dropbox browser paper", "path_display": "/Dropbox browser paper"}
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch r.URL.Path {
	case "/oauth2/token":
		if r.ParseForm() != nil || r.FormValue("client_id") != "local-dropbox-app" || r.FormValue("client_secret") != "local-dropbox-fixture" {
			http.Error(w, "bad client authorization", http.StatusBadRequest)
			return
		}
		if r.FormValue("grant_type") == "authorization_code" && r.FormValue("code") == "local-code" && len(r.FormValue("code_verifier")) == 43 {
			reply(map[string]string{"account_id": "dbid:browser", "refresh_token": "local-refresh", "access_token": "local-access"})
		} else if r.FormValue("grant_type") == "refresh_token" && r.FormValue("refresh_token") == "local-refresh" {
			reply(map[string]string{"access_token": "local-access"})
		} else {
			http.Error(w, "bad fixture grant", http.StatusBadRequest)
		}
	case "/2/auth/token/revoke":
		if r.Header.Get("Authorization") == "Bearer local-access" {
			p.revoked.Store(true)
		}
	case "/2/files/list_folder":
		var args map[string]any
		if json.NewDecoder(r.Body).Decode(&args) != nil || r.Header.Get("Authorization") != "Bearer local-access" {
			http.Error(w, "bad list request", http.StatusBadRequest)
			return
		}
		entries := []map[string]string{}
		if args["path"] == "" && p.created.Load() {
			entries = append(entries, folder)
		}
		if args["path"] == "id:fixture-browser" {
			if file := p.file.Load(); file != nil {
				reply(map[string]any{"entries": []any{file}})
				return
			}
		}
		reply(map[string]any{"entries": entries})
	case "/2/files/create_folder_v2":
		p.created.Store(true)
		reply(map[string]any{"metadata": folder})
	case "/2/files/upload":
		data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil || !strings.Contains(r.Header.Get("Dropbox-API-Arg"), "main.tex") {
			http.Error(w, "bad upload", http.StatusBadRequest)
			return
		}
		inner := sha256.Sum256(data)
		outer := sha256.Sum256(inner[:])
		file := map[string]any{".tag": "file", "id": "id:fixture-browser-file", "name": "main.tex",
			"path_display": "/Dropbox browser paper/main.tex", "rev": "0000000001", "size": len(data),
			"content_hash": hex.EncodeToString(outer[:])}
		p.file.Store(file)
		p.uploaded.Store(true)
		reply(file)
	default:
		http.NotFound(w, r)
	}
}
