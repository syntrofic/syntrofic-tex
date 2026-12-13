package dropboxsync

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration"
	"github.com/syntrofic/syntrofic-tex/backend/internal/gitbridge"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestDropboxAccountAndProjects(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_TEST_DROPBOX_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("set the disposable PostgreSQL Dropbox test database")
	}
	ctx := t.Context()
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := postgres.Migrate(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	addUser := func() string {
		id := hex.EncodeToString([]byte(nonce()[:12]))
		if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users (id,issuer,subject) VALUES ($1,'http://localhost',$1)`, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	owner, reader := addUser(), addUser()
	defer func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id IN ($1,$2)`, owner, reader)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id IN ($1,$2)`, owner, reader)
	}()
	fixture := &dropboxFixture{entries: map[string]fixtureEntry{}}
	remote := httptest.NewServer(fixture)
	defer remote.Close()
	projectService := projects.New(db)
	documents := collaboration.NewStore(db)
	backend := projectService.GitProjectBackend(documents.ReplaceGitDocumentInTx)
	service, err := New(db, projectService, backend, Config{
		PublicURL: remote.URL, AppKey: "fixture-app", AppSecret: "local-fixture-only",
		AppName: "Test App Folder", EncryptionKey: base64.RawURLEncoding.EncodeToString(make([]byte, 32)),
		HTTPClient: remote.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	service.provider.api, service.provider.contentAPI = remote.URL, remote.URL

	start, err := service.authorize(ctx, owner, "owner-browser-session")
	if err != nil {
		t.Fatal(err)
	}
	authURL, err := url.Parse(start)
	if err != nil {
		t.Fatal(err)
	}
	query := authURL.Query()
	state := query.Get("state")
	if query.Get("token_access_type") != "offline" || query.Get("code_challenge_method") != "S256" ||
		!strings.HasSuffix(query.Get("redirect_uri"), callbackPath) || len(state) != 43 {
		t.Fatal("OAuth redirect missing callback, offline token, random state or PKCE")
	}
	if _, err := service.consumeFlow(ctx, owner, "another-session", state); !errors.Is(err, errState) {
		t.Fatalf("another session consumed OAuth state: %v", err)
	}
	if _, err := service.consumeFlow(ctx, reader, "owner-browser-session", state); !errors.Is(err, errState) {
		t.Fatalf("another account consumed OAuth state: %v", err)
	}
	verifier, err := service.consumeFlow(ctx, owner, "owner-browser-session", state)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(verifier))
	fixture.challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	if fixture.challenge != query.Get("code_challenge") {
		t.Fatal("PKCE challenge differs from stored verifier")
	}
	if _, err := service.consumeFlow(ctx, owner, "owner-browser-session", state); !errors.Is(err, errState) {
		t.Fatalf("replayed OAuth callback: %v", err)
	}
	if err := service.link(ctx, owner, "fixture-code", verifier); err != nil {
		t.Fatal(err)
	}
	if err := service.link(ctx, reader, "fixture-code", verifier); !errors.Is(err, errConflict) {
		t.Fatalf("duplicate Dropbox identity: %v", err)
	}
	var saved []byte
	if err := db.QueryRowContext(ctx, `SELECT refresh_token FROM syntrofic_tex.dropbox_accounts WHERE user_id=$1`, owner).Scan(&saved); err != nil ||
		strings.Contains(string(saved), "fixture-refresh") {
		t.Fatal("Dropbox refresh grant was not encrypted")
	}

	paper, err := projectService.Create(ctx, owner, "Dropbox paper", "blank")
	if err != nil {
		t.Fatal(err)
	}
	readOnly, err := projectService.Create(ctx, reader, "Invited paper", "blank")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_members (project_id,user_id,role)
		VALUES ($1,$2,'readOnly')`, readOnly.ID, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := service.projects.SyncableProject(ctx, db, reader, paper.ID); !errors.Is(err, projects.ErrNotFound) {
		t.Fatalf("non-member can access Dropbox project mapping: %v", err)
	}
	if err := service.runOne(ctx); err != nil {
		t.Fatalf("initial sync: %v", err)
	}
	initial := fixture.content("/Dropbox paper/main.tex")
	if len(initial) == 0 || len(fixture.content("/Invited paper/main.tex")) == 0 {
		t.Fatal("owner or invited reader's project was not exported")
	}
	var pending bool
	if err := db.QueryRowContext(ctx, `SELECT pending FROM syntrofic_tex.dropbox_jobs WHERE user_id=$1`, owner).Scan(&pending); err != nil || pending {
		t.Fatalf("idle queue remained pending: %v", err)
	}

	fixture.add("/Dropbox paper/sections/证明.tex", "Dropbox addition")
	fixture.add("/Invited paper/main.tex", "Dropbox changes must stay away from the source for a reader")
	fixture.add("/Cloud original/notes/main.tex", "\\documentclass{article}\n\\begin{document}Dropbox import\\end{document}")
	payload := `{"list_folder":{"accounts":["dbid:fixture"]}}`
	mux := http.NewServeMux()
	service.Register(mux)
	notify := func(signature string, expected int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/dropbox/webhook", strings.NewReader(payload))
		req.Header.Set("X-Dropbox-Signature", signature)
		out := httptest.NewRecorder()
		mux.ServeHTTP(out, req)
		if out.Code != expected {
			t.Fatalf("webhook status %d, expected %d", out.Code, expected)
		}
	}
	notify("not-a-signature", http.StatusForbidden)
	mac := hmac.New(sha256.New, []byte("local-fixture-only"))
	_, _ = io.WriteString(mac, payload)
	notify(hex.EncodeToString(mac.Sum(nil)), http.StatusOK)
	if err := service.runOne(ctx); err != nil {
		t.Fatalf("webhook synchronization: %v", err)
	}
	got, err := projectService.Snapshot(ctx, owner, paper.ID)
	if err != nil || snapshotContent(got, "sections/证明.tex") != "Dropbox addition" {
		t.Fatalf("Dropbox file did not reach the workspace: %v", err)
	}
	readerProject, err := projectService.Snapshot(ctx, reader, readOnly.ID)
	if err != nil || strings.HasPrefix(snapshotContent(readerProject, "main.tex"), "Dropbox changes") {
		t.Fatalf("a read-only Dropbox account modified source: %v", err)
	}
	var imported string
	err = db.QueryRowContext(ctx, `SELECT project_id FROM syntrofic_tex.dropbox_projects
		WHERE user_id=$1 AND folder_name='Cloud original'`, owner).Scan(&imported)
	if err != nil {
		t.Fatalf("Dropbox-only folder did not create a project: %v", err)
	}
	importedProject, err := projectService.Snapshot(ctx, owner, imported)
	if err != nil || !strings.Contains(snapshotContent(importedProject, "notes/main.tex"), "Dropbox import") {
		t.Fatalf("Dropbox import lost nested path: %v", err)
	}

	files := []gitbridge.File{{Path: "main.tex", Content: []byte("Local source revision")}}
	if err := backend.SyncTree(ctx, paper.ID, owner, got.Revision, files, "dropbox-test", func(*sql.Tx, int64) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := service.scanChanges(ctx); err != nil {
		t.Fatal(err)
	}
	if err := service.runOne(ctx); err != nil {
		t.Fatalf("outbound sync after edit/deletion: %v", err)
	}
	if fixture.content("/Dropbox paper/main.tex") != "Local source revision" || fixture.content("/Dropbox paper/sections/证明.tex") != "" {
		t.Fatal("Dropbox did not reflect local update and revision-guarded removal")
	}

	fixture.add("/Dropbox paper/main.tex", "Remote competing edit")
	current, err := projectService.Snapshot(ctx, owner, paper.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := backend.SyncTree(ctx, paper.ID, owner, current.Revision,
		[]gitbridge.File{{Path: "main.tex", Content: []byte("Local competing edit")}}, "dropbox-test",
		func(*sql.Tx, int64) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := service.syncAccount(ctx, owner); !errors.Is(err, errFilesConflict) {
		t.Fatalf("independent changes were overwritten: %v", err)
	}
	current, err = projectService.Snapshot(ctx, owner, paper.ID)
	if err != nil || snapshotContent(current, "main.tex") != "Local competing edit" ||
		fixture.content("/Dropbox paper/main.tex") != "Remote competing edit" {
		t.Fatal("conflict did not keep both versions")
	}

	previous, err := service.access(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.unlink(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if linked, err := service.Linked(ctx, owner); err != nil || linked || !fixture.revoked || fixture.content("/Dropbox paper/main.tex") == "" {
		t.Fatal("unlink did not revoke locally, notify Dropbox and keep remote project data")
	}
	if err := service.link(ctx, owner, "fixture-code", verifier); err != nil {
		t.Fatal(err)
	}
	if err := lockAccount(ctx, db, previous); !errors.Is(err, errUnlinked) {
		t.Fatalf("stale connection survived unlink/relink: %v", err)
	}
}

func snapshotContent(snapshot projects.Snapshot, path string) string {
	for _, file := range snapshot.Files {
		if file.Path == path {
			return string(file.Content)
		}
	}
	return ""
}

type fixtureEntry struct {
	remoteEntry
	Data string
}

type dropboxFixture struct {
	mu        sync.Mutex
	entries   map[string]fixtureEntry
	version   int
	challenge string
	revoked   bool
}

func (f *dropboxFixture) store(path, kind, data string) fixtureEntry {
	f.version++
	item := fixtureEntry{remoteEntry: remoteEntry{
		Kind: kind, ID: fmt.Sprintf("id:%010d", f.version), Name: path[strings.LastIndexByte(path, '/')+1:],
		DisplayPath: path, Hash: contentHash([]byte(data)), Revision: fmt.Sprintf("%010x", f.version), Size: int64(len(data)),
	}, Data: data}
	f.entries[strings.ToLower(path)] = item
	return item
}

func (f *dropboxFixture) add(path, data string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if index := strings.IndexByte(path[1:], '/'); index >= 0 {
		folder := path[:index+1]
		if _, ok := f.entries[strings.ToLower(folder)]; !ok {
			f.store(folder, "folder", "")
		}
	}
	f.store(path, "file", data)
}

func (f *dropboxFixture) content(path string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.entries[strings.ToLower(path)].Data
}

func (f *dropboxFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	reject := func(summary string) {
		w.WriteHeader(http.StatusConflict)
		reply(map[string]string{"error_summary": summary})
	}
	if r.URL.Path == "/oauth2/token" {
		if err := r.ParseForm(); err != nil || r.Form.Get("client_id") != "fixture-app" || r.Form.Get("client_secret") != "local-fixture-only" {
			http.Error(w, "invalid OAuth client", http.StatusUnauthorized)
			return
		}
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			digest := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			if r.Form.Get("code") != "fixture-code" || base64.RawURLEncoding.EncodeToString(digest[:]) != f.challenge {
				http.Error(w, "invalid OAuth verifier", http.StatusUnauthorized)
				return
			}
			reply(credentials{Access: "fixture-access", Refresh: "fixture-refresh", AccountID: "dbid:fixture"})
		case "refresh_token":
			if r.Form.Get("refresh_token") != "fixture-refresh" {
				http.Error(w, "invalid refresh grant", http.StatusUnauthorized)
				return
			}
			reply(credentials{Access: "fixture-access"})
		}
		return
	}
	if r.Header.Get("Authorization") != "Bearer fixture-access" {
		http.Error(w, "invalid fixture bearer", http.StatusUnauthorized)
		return
	}
	args := map[string]any{}
	if header := r.Header.Get("Dropbox-API-Arg"); header != "" {
		_ = json.Unmarshal([]byte(header), &args)
	} else {
		_ = json.NewDecoder(r.Body).Decode(&args)
	}
	path, _ := args["path"].(string)
	key := strings.ToLower(path)
	switch r.URL.Path {
	case "/2/auth/token/revoke":
		f.revoked = true
	case "/2/files/list_folder":
		items := []remoteEntry{}
		if path == "" {
			for _, entry := range f.entries {
				if strings.Count(entry.DisplayPath, "/") == 1 {
					items = append(items, entry.remoteEntry)
				}
			}
		} else {
			prefix := ""
			for _, entry := range f.entries {
				if entry.Kind == "folder" && entry.ID == path {
					prefix = entry.DisplayPath + "/"
				}
			}
			if prefix == "" {
				reject("path/not_found/")
				return
			}
			for _, entry := range f.entries {
				if strings.HasPrefix(entry.DisplayPath, prefix) {
					items = append(items, entry.remoteEntry)
				}
			}
		}
		reply(map[string]any{"entries": items, "cursor": "fixture-cursor", "has_more": false})
	case "/2/files/create_folder_v2":
		if existing := f.entries[key]; existing.ID != "" {
			reject("path/conflict/folder/")
			return
		}
		reply(map[string]remoteEntry{"metadata": f.store(path, "folder", "").remoteEntry})
	case "/2/files/download":
		if entry := f.entries[key]; entry.ID != "" {
			_, _ = io.WriteString(w, entry.Data)
		} else {
			reject("path/not_found/")
		}
	case "/2/files/upload":
		mode, _ := args["mode"].(map[string]any)
		existing := f.entries[key]
		if existing.ID != "" && mode["update"] != existing.Revision {
			reject("path/conflict/file/")
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "invalid fixture upload", http.StatusBadRequest)
			return
		}
		reply(f.store(path, "file", string(body)).remoteEntry)
	case "/2/files/delete_v2":
		if existing := f.entries[key]; existing.ID == "" || existing.Revision != args["parent_rev"] {
			reject("path_lookup/not_found/")
			return
		}
		delete(f.entries, key)
	default:
		http.NotFound(w, r)
	}
}
