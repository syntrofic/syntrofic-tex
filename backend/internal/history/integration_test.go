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
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/Deln0r/ygo"
	"github.com/syntrofic/syntrofic-tex/backend/internal/annotations"
	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/anchors"
	"github.com/syntrofic/syntrofic-tex/backend/internal/history"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestProjectHistoryUsesCommittedRevisions(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_HISTORY_TEST_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	}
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
	store := collaboration.NewStore(db)
	review := annotations.New(db, nil)
	review.SetTrackedChanges(store, projectService.LockProjectEvents, nil)
	review.Register(router)
	versions := history.New(db, projectService, func(_ context.Context, id, event string, args ...any) {
		if id != project.ID || len(args) == 0 {
			t.Fatalf("malformed restoration event %s %v", id, args)
		}
		events = append(events, event)
	})
	versions.Register(router)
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

	t.Run("restores review ranges without rewinding discussion", func(t *testing.T) {
		view, err := projectService.OpenProject(ctx, owner, project.ID)
		require(t, err)
		root := *view.RootDocID
		name := collaboration.Name(project.ID, root)
		require(t, store.Seed(ctx, name))
		_, update, err := store.ReadState(ctx, name)
		require(t, err)
		replica := ygo.NewDoc()
		require(t, ygo.ApplyUpdate(replica, update))
		text := ygo.NewText(replica, "latex")
		content := text.String()
		offset := func(value string) int {
			byteOffset := strings.Index(content, value)
			if byteOffset < 0 {
				t.Fatalf("fixture no longer includes %q", value)
			}
			return len(utf16.Encode([]rune(content[:byteOffset])))
		}
		const kept = "0123456789abcdef01234567"
		const deleted = "0123456789abcdef01234568"
		for _, id := range []string{kept, deleted} {
			start := offset("Language setting")
			anchor, err := anchors.Create(text, start, start+len("Language setting"))
			require(t, err)
			body, err := json.Marshal(map[string]any{"content": id, "documentId": root, "anchor": anchor})
			require(t, err)
			request("POST", "/thread/"+id+"/messages", reviewerToken, string(body), 204)
		}
		thread := "/doc/" + root + "/thread/" + kept
		request("POST", thread+"/resolve", reviewerToken, "", 204)

		edit := replica.WriteTxn()
		title := uint64(offset("Your Paper"))
		require(t, text.Delete(edit, title, uint64(len("Your Paper"))))
		require(t, text.Insert(edit, title, "历史稿🧪"))
		edit.Commit()
		changed, err := store.CommitUpdate(ctx, name, reviewer, ygo.EncodeStateAsUpdate(replica))
		require(t, err)
		state, err := projectService.Snapshot(ctx, owner, project.ID)
		require(t, err)
		historicalVersion := state.Revision

		var saved struct {
			Chunk struct {
				History struct {
					Snapshot struct {
						Files map[string]struct {
							Content  string `json:"content"`
							Comments []struct {
								ID       string
								Resolved bool
							}
							Tracked []json.RawMessage `json:"trackedChanges"`
						}
					}
				}
			}
		}
		latest := request("GET", "/latest/history", reviewerToken, "", 200)
		require(t, json.Unmarshal(latest, &saved))
		historicalFile := saved.Chunk.History.Snapshot.Files["main.tex"]
		if len(historicalFile.Tracked) != 2 || len(historicalFile.Comments) != 2 ||
			!strings.Contains(historicalFile.Content, "Your Paper") || !strings.Contains(historicalFile.Content, "历史稿🧪") ||
			!bytes.Contains(latest, []byte(`"resolved":true`)) {
			t.Fatalf("historical chunk did not preserve ghost text and pending review data: %s", latest)
		}
		verifyZip(t, request("GET", fmt.Sprintf("/version/%d/zip", historicalVersion), ownerToken, "", 200), changed.After)

		request("POST", thread+"/reopen", reviewerToken, "", 204)
		request("POST", "/thread/"+kept+"/messages", ownerToken, `{"content":"Reply written after this version"}`, 204)
		request("DELETE", "/doc/"+root+"/thread/"+deleted, ownerToken, "", 204)
		var ids []string
		for _, mark := range changed.Tracked {
			ids = append(ids, mark.ID)
		}
		payload, err := json.Marshal(map[string][]string{"change_ids": ids})
		require(t, err)
		request("POST", "/doc/"+root+"/changes/accept", ownerToken, string(payload), 204)

		inspect := func(documentID string, hasReview bool) {
			t.Helper()
			var ranges []struct {
				ID     string
				Ranges struct {
					Changes  []json.RawMessage
					Comments []struct {
						ID string
						Op struct {
							Position int    `json:"p"`
							Content  string `json:"c"`
						}
					}
				}
			}
			require(t, json.Unmarshal(request("GET", "/ranges", reviewerToken, "", 200), &ranges))
			for _, result := range ranges {
				if result.ID != documentID {
					continue
				}
				if !hasReview || len(result.Ranges.Changes) != 2 || len(result.Ranges.Comments) != 1 ||
					result.Ranges.Comments[0].Op.Content != "Language setting" ||
					result.Ranges.Comments[0].Op.Position != offset("Language setting") {
					t.Fatalf("unexpected restored ranges on %q: %+v", documentID, result)
				}
				return
			}
			if hasReview {
				t.Fatalf("did not find restored review ranges on %q", documentID)
			}
		}
		readThreads := func() map[string]struct {
			Resolved bool
			Resolver string `json:"resolved_by_user_id"`
			Messages []struct{ ID, Content string }
		} {
			t.Helper()
			var threads map[string]struct {
				Resolved bool
				Resolver string `json:"resolved_by_user_id"`
				Messages []struct{ ID, Content string }
			}
			require(t, json.Unmarshal(request("GET", "/threads", reviewerToken, "", 200), &threads))
			return threads
		}
		restorePath := fmt.Sprintf(`{"version":%d,"pathname":"main.tex"}`, historicalVersion)
		require(t, json.Unmarshal(request("POST", "/revert_file", ownerToken, restorePath, 200), &restored))
		inspect(restored.ID, true)
		inPlace := readThreads()[kept]
		if !inPlace.Resolved || inPlace.Resolver != owner || len(inPlace.Messages) != 2 ||
			inPlace.Messages[1].Content != "Reply written after this version" || len(readThreads()) != 1 {
			t.Fatalf("did not restore thread state with current messages: %+v", inPlace)
		}
		request("POST", "/doc/"+restored.ID+"/rename", ownerToken, `{"name":"working-main.tex"}`, 204)
		require(t, json.Unmarshal(request("POST", "/restore_file", ownerToken, restorePath, 200), &restored))
		inspect(restored.ID, false)
		require(t, json.Unmarshal(request("POST", "/revert_file", ownerToken, restorePath, 200), &restored))
		inspect(restored.ID, true)
		discussions := readThreads()
		if len(discussions) != 2 || !slices.Contains(events, "new-comment-threads") {
			t.Fatalf("a surviving thread was not duplicated: %v, events %v", discussions, events)
		}
		for id, copy := range discussions {
			if id != kept && (!copy.Resolved || len(copy.Messages) != 2 || copy.Messages[1].ID == inPlace.Messages[1].ID) {
				t.Fatalf("new discussion did not copy the original conversation: %+v", copy)
			}
		}
		request("POST", "/revert-project", ownerToken, fmt.Sprintf(`{"version":%d}`, historicalVersion), 200)
		final, err := projectService.OpenProject(ctx, owner, project.ID)
		require(t, err)
		inspect(*final.RootDocID, true)
		if len(readThreads()) != 1 {
			t.Fatalf("removed documents still expose live discussions: %+v", readThreads())
		}
	})

	t.Run("version tools reuse committed history and editor visibility", func(t *testing.T) {
		member := history.VersionAccess{ProjectID: project.ID, UserID: reviewer}
		admin := history.VersionAccess{ProjectID: project.ID, UserID: owner, Administrator: true}
		const mainPath = "main.tex"
		body, err := versions.ReadFileAtVersion(ctx, member, mainPath, 1)
		require(t, err)
		if body != main.Content {
			t.Fatal("historical read did not return the committed document")
		}
		if _, err := versions.ReadFileAtVersion(ctx, member, "frog.jpg", 1); err == nil || !strings.Contains(err.Error(), "binary file") {
			t.Fatalf("binary historical file = %v", err)
		}
		var latest int64
		require(t, db.QueryRowContext(ctx, `SELECT revision FROM syntrofic_tex.projects WHERE id=$1`, project.ID).Scan(&latest))
		if _, err := versions.CompareVersions(ctx, member, 1, latest+1, nil); err == nil || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("future history version = %v", err)
		}
		created, err := versions.SaveVersion(ctx, member, nil, "Reviewer MCP label")
		require(t, err)
		if created.Version != latest {
			t.Fatalf("label used version %d instead of %d", created.Version, latest)
		}
		if err := versions.RestoreVersion(ctx, member, latest, nil); err == nil || !strings.Contains(err.Error(), "cannot edit") {
			t.Fatalf("reviewer restore = %v", err)
		}
		require(t, versions.DeleteVersion(ctx, admin, created.ID))
		if _, err := versions.ListVersions(ctx, history.VersionAccess{ProjectID: project.ID, UserID: stranger}); !errors.Is(err, projects.ErrNotFound) {
			t.Fatalf("uninvited project history = %v", err)
		}
		_, err = db.ExecContext(ctx, `UPDATE syntrofic_tex.history_revisions
			SET changed_at=CURRENT_TIMESTAMP-interval '2 days' WHERE project_id=$1 AND version<$2`, project.ID, latest)
		require(t, err)
		_, err = db.ExecContext(ctx, `INSERT INTO syntrofic_tex.account_feature_overrides(user_id,versioning) VALUES($1,false)
			ON CONFLICT(user_id) DO UPDATE SET versioning=false`, owner)
		require(t, err)
		batch, err := versions.ListChanges(ctx, member, nil)
		require(t, err)
		if len(batch.Changes) != 1 || batch.Changes[0].To != latest || batch.Before != nil || batch.Note == "" {
			t.Fatalf("24-hour history selection = %+v", batch)
		}
		if _, err := versions.ReadFileAtVersion(ctx, member, mainPath, 1); err == nil || !strings.Contains(err.Error(), "full project history") {
			t.Fatalf("history before editor visibility = %v", err)
		}
		// HTTP routes must enforce the same 24-hour visibility boundary when versioning=false.
		request("GET", "/diff?from=1&to=2&pathname=main.tex", reviewerToken, "", 403)
		request("GET", "/filetree/diff?from=1&to=2", reviewerToken, "", 403)
		request("GET", "/changes?since=1&paginated=true", reviewerToken, "", 403)
		request("GET", "/version/1/zip", reviewerToken, "", 403)
		request("POST", "/labels", reviewerToken, `{"version":1,"comment":"blocked"}`, 403)
		request("POST", "/revert_file", ownerToken, `{"version":1,"pathname":"main.tex"}`, 403)
		request("POST", "/revert-project", ownerToken, `{"version":1}`, 403)
		probed := request("GET", "/updates?before=2&min_count=5", reviewerToken, "", 200)
		if !bytes.Contains(probed, []byte(`"updates":[]`)) || bytes.Contains(probed, []byte(`"nextBeforeTimestamp"`)) {
			t.Fatalf("HTTP /updates probe leaked pre-cutoff revisions: %s", probed)
		}
		body, err = versions.ReadFileAtVersion(ctx, admin, mainPath, 1)
		require(t, err)
		if body != main.Content {
			t.Fatal("administrator could not read the same historical document")
		}
		require(t, versions.RestoreVersion(ctx, admin, 1, nil))
	})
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
