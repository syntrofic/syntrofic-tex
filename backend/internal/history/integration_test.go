package history_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/Deln0r/ygo"
	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration"
	"github.com/syntrofic/syntrofic-tex/backend/internal/history"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestProjectHistoryUsesCommittedRevisions(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_HISTORY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_HISTORY_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	ctx := t.Context()
	db, err := postgres.Open(dsn)
	require(t, err)
	defer db.Close()
	require(t, postgres.Migrate(ctx, db, slog.New(slog.DiscardHandler)))

	oidc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := "http://" + r.Host
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer": origin, "authorization_endpoint": origin + "/authorize",
			"token_endpoint": origin + "/token", "jwks_uri": origin + "/jwks",
		})
	}))
	defer oidc.Close()
	identity, err := auth.New(ctx, db, auth.Config{
		Issuer: oidc.URL, ClientID: "test-history", ClientSecret: "local-fixture",
		RedirectURL: "http://127.0.0.1:8080/auth/callback",
	})
	require(t, err)
	seed := func(name string) (string, string) {
		var random [32]byte
		rand.Read(random[:])
		id := hex.EncodeToString(random[:12])
		token := base64.RawURLEncoding.EncodeToString(random[:])
		_, err := db.ExecContext(ctx, `
			INSERT INTO syntrofic_tex.users (id,issuer,subject,first_name) VALUES ($1,'history-test',$1,$2)`, id, name)
		require(t, err)
		digest := sha256.Sum256([]byte(token))
		_, err = db.ExecContext(ctx, `
			INSERT INTO syntrofic_tex.sessions (token_hash,user_id,expires_at)
			VALUES ($1,$2,CURRENT_TIMESTAMP + interval '1 hour')`, digest[:], id)
		require(t, err)
		return id, token
	}
	owner, ownerToken := seed("Owner")
	reviewer, reviewerToken := seed("Reviewer")
	stranger, strangerToken := seed("Uninvited")
	projectService := projects.New(db)
	project, err := projectService.Create(ctx, owner, "Versioned fixture", "example")
	require(t, err)
	defer func() {
		_, _ = db.Exec("DELETE FROM syntrofic_tex.projects WHERE id = $1", project.ID)
		_, _ = db.Exec("DELETE FROM syntrofic_tex.users WHERE id IN ($1,$2,$3)", owner, reviewer, stranger)
	}()
	_, err = db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_members (project_id,user_id,role) VALUES ($1,$2,'review')`, project.ID, reviewer)
	require(t, err)

	var events []string
	router := http.NewServeMux()
	projectService.Register(router, func(r *http.Request) (string, bool) { return auth.UserID(r.Context()) })
	history.New(db, projectService, func(_ context.Context, id, event string, args ...any) {
		if id != project.ID || len(args) == 0 {
			t.Fatalf("malformed restoration event %s %v", id, args)
		}
		events = append(events, event)
	}).Register(router)
	app := identity.Middleware(router)
	request := func(method, endpoint, token, body string, status int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, "/project/"+project.ID+endpoint, strings.NewReader(body))
		if token != "" {
			req.AddCookie(&http.Cookie{Name: "syntrofic_tex_session", Value: token})
		}
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		app.ServeHTTP(res, req)
		if res.Code != status {
			t.Fatalf("%s %s: got %d expected %d: %s", method, endpoint, res.Code, status, res.Body)
		}
		return res.Body.Bytes()
	}
	request("GET", "/updates", "", "", 401)
	request("GET", "/updates", strangerToken, "", 404)
	view, err := projectService.OpenProject(ctx, owner, project.ID)
	require(t, err)
	if view.RootDocID == nil {
		t.Fatal("example project missing its main document")
	}
	root := *view.RootDocID
	main, err := projectService.ReadDocument(ctx, owner, project.ID, root)
	require(t, err)
	prefix := "% 历史🧪\n"
	store := collaboration.NewStore(db)
	document := collaboration.Name(project.ID, root)
	require(t, store.Seed(ctx, document))
	_, initial, err := store.ReadState(ctx, document)
	require(t, err)
	doc := ygo.NewDoc()
	require(t, ygo.ApplyUpdate(doc, initial))
	text := ygo.NewText(doc, "latex")
	edit := doc.WriteTxn()
	require(t, text.Insert(edit, 0, prefix))
	edit.Commit()
	_, err = store.Commit(ctx, document, owner, ygo.EncodeStateAsUpdate(doc))
	require(t, err)

	var nested projects.Folder
	require(t, json.Unmarshal(request("POST", "/folder", ownerToken, `{"name":"chapters"}`, 200), &nested))
	var chapter projects.Document
	require(t, json.Unmarshal(request("POST", "/doc", ownerToken, `{"name":"old.tex","parent_folder_id":"`+nested.ID+`"}`, 200), &chapter))
	request("POST", "/doc/"+chapter.ID+"/rename", ownerToken, `{"name":"renamed.tex"}`, 204)
	request("DELETE", "/doc/"+chapter.ID, ownerToken, "", 204)

	createdLabel := request("POST", "/labels", reviewerToken, `{"version":2,"comment":"First draft"}`, 200)
	var label struct{ ID string }
	require(t, json.Unmarshal(createdLabel, &label))
	timeline := request("GET", "/updates?before=2&min_count=1", reviewerToken, "", 200)
	for _, expected := range []string{`"fromV":1`, `"toV":2`, `"first_name":"Owner"`, `"comment":"First draft"`, `"nextBeforeTimestamp":1`} {
		if !bytes.Contains(timeline, []byte(expected)) {
			t.Fatalf("missing %s in %s", expected, timeline)
		}
	}
	request("DELETE", "/labels/"+label.ID, ownerToken, "", 204)
	if labels := request("GET", "/labels", reviewerToken, "", 200); string(labels) != "[]\n" {
		t.Fatalf("expected no labels: %s", labels)
	}
	diff := request("GET", "/diff?from=1&to=2&pathname=main.tex", reviewerToken, "", 200)
	if !bytes.Contains(diff, []byte(prefix[:len(prefix)-1])) {
		t.Fatalf("missing exact history text from diff: %s", diff)
	}
	tree := request("GET", "/filetree/diff?from=4&to=6", reviewerToken, "", 200)
	for _, expected := range []string{`"operation":"removed"`, `"pathname":"chapters/old.tex"`, `"newPathname":"chapters/renamed.tex"`, `"deletedAtV":5`} {
		if !bytes.Contains(tree, []byte(expected)) {
			t.Fatalf("missing %s in %s", expected, tree)
		}
	}
	transient := request("GET", "/filetree/diff?from=3&to=6", reviewerToken, "", 200)
	if !bytes.Contains(transient, []byte(`"pathname":"chapters/renamed.tex","operation":"removed","editable":true,"deletedAtV":5`)) {
		t.Fatalf("missing removed file which was created inside the range: %s", transient)
	}
	changes := request("GET", "/changes?since=1&paginated=true", reviewerToken, "", 200)
	for _, expected := range []string{`"textOperation"`, `"pathname":"chapters/renamed.tex"`, `"hasMore":false`} {
		if !bytes.Contains(changes, []byte(expected)) {
			t.Fatalf("missing %s in %s", expected, changes)
		}
	}
	latest := request("GET", "/latest/history", reviewerToken, "", 200)
	if !bytes.Contains(latest, []byte(`"startVersion":6`)) {
		t.Fatalf("wrong latest snapshot: %s", latest)
	}
	verifyZip(t, request("GET", "/version/1/zip", reviewerToken, "", 200), main.Content)

	request("POST", "/restore_file", reviewerToken, `{"version":5,"pathname":"chapters/renamed.tex"}`, 403)
	var restored struct{ ID, Type string }
	require(t, json.Unmarshal(request("POST", "/restore_file", ownerToken,
		`{"version":5,"pathname":"chapters/renamed.tex"}`, 200), &restored))
	if restored.ID == chapter.ID || restored.Type != "doc" {
		t.Fatalf("unexpected restored document: %+v", restored)
	}
	request("POST", "/revert_file", ownerToken, `{"version":1,"pathname":"main.tex"}`, 200)
	view, err = projectService.OpenProject(ctx, owner, project.ID)
	require(t, err)
	if view.RootDocID == nil || *view.RootDocID == root {
		t.Fatal("reinstating the main file did not update the project root")
	}
	mainAgain, err := projectService.ReadDocument(ctx, owner, project.ID, *view.RootDocID)
	require(t, err)
	if mainAgain.Content != main.Content || mainAgain.Version != 0 {
		t.Fatal("restored document did not use the exact source with a new collaboration identity")
	}
	var allRestored []struct{ Path, Type string }
	require(t, json.Unmarshal(request("POST", "/revert-project", ownerToken, `{"version":2}`, 200), &allRestored))
	if len(allRestored) != 3 || !slices.Contains(events, "rootDocUpdated") || !slices.Contains(events, "reciveNewDoc") {
		t.Fatalf("restore result %v dispatched %v", allRestored, events)
	}
	snapshot, err := projectService.Snapshot(ctx, owner, project.ID)
	require(t, err)
	if snapshot.Revision != 9 || len(snapshot.Files) != 3 {
		t.Fatalf("restoration failed to recover project, revision %d files %d", snapshot.Revision, len(snapshot.Files))
	}
	var restoredSource string
	for _, file := range snapshot.Files {
		if file.Path == "main.tex" {
			restoredSource = string(file.Content)
		}
	}
	if restoredSource != prefix+main.Content {
		t.Fatal("project restoration did not restore intended compilation input")
	}
	if result := request("GET", "/updates?min_count=1", ownerToken, "", 200); !bytes.Contains(result, []byte(`"kind":"project-restore"`)) {
		t.Fatalf("history did not record restore activity: %s", result)
	}
}

func verifyZip(t *testing.T, payload []byte, main string) {
	t.Helper()
	archive, err := zip.NewReader(bytes.NewReader(payload), int64(len(payload)))
	require(t, err)
	file, err := archive.Open("main.tex")
	require(t, err)
	defer file.Close()
	data, err := io.ReadAll(file)
	require(t, err)
	if string(data) != main {
		t.Fatal("archive contains a different version than the request")
	}
	if !slices.ContainsFunc(archive.File, func(entry *zip.File) bool { return entry.Name == "frog.jpg" }) {
		t.Fatal("archive omitted the historical attachment")
	}
}

func require(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
