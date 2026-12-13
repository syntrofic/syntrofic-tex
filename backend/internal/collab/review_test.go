package collab

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/Deln0r/ygo"
		"github.com/syntrofic/syntrofic-tex/backend/internal/crdt"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestReviewCommentRemainsAnchoredAfterConcurrentTextEdits(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_REVIEW_TEST_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_REVIEW_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	ctx := t.Context()
	db, err := postgres.Open(dsn)
	check(t, err)
	defer db.Close()
	check(t, postgres.Migrate(ctx, db, slog.New(slog.DiscardHandler)))
	discovery := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		issuer := "http://" + r.Host
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer": issuer, "authorization_endpoint": issuer + "/authorize",
			"token_endpoint": issuer + "/token", "jwks_uri": issuer + "/jwks",
		})
	}))
	defer discovery.Close()
	identity, err := iam.New(ctx, db, iam.Config{
		Issuer: discovery.URL, ClientID: "test-review", ClientSecret: "fixture",
		RedirectURL: "http://127.0.0.1:8080/auth/callback",
	})
	check(t, err)
	seed := func(name string) (id, token string) {
		id = kernel.NewObjectID()
		token = base64.RawURLEncoding.EncodeToString([]byte(id + "review!!"))
		hash := sha256.Sum256([]byte(token))
		_, err := db.ExecContext(ctx, `
			INSERT INTO syntrofic_tex.users (id,issuer,subject,first_name) VALUES ($1,'review-test',$1,$2)`, id, name)
		check(t, err)
		_, err = db.ExecContext(ctx, `
			INSERT INTO syntrofic_tex.sessions (token_hash,user_id,expires_at)
			VALUES ($1,$2,CURRENT_TIMESTAMP + interval '1 hour')`, hash[:], id)
		check(t, err)
		return id, token
	}
	owner, ownerToken := seed("Owner")
	reviewer, reviewToken := seed("Reviewer")
	reader, readToken := seed("Reader")
	restricted, restrictedToken := seed("Link reader")
	projectsService := projects.New(db)
	project, err := projectsService.Create(ctx, owner, "Review fixture", "")
	check(t, err)
	defer func() {
		_, _ = db.Exec("DELETE FROM syntrofic_tex.projects WHERE id = $1", project.ID)
		_, _ = db.Exec("DELETE FROM syntrofic_tex.users WHERE id IN ($1,$2,$3,$4)", owner, reviewer, reader, restricted)
	}()
	_, err = db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_members (project_id,user_id,role)
		VALUES ($1,$2,'review'), ($1,$3,'readOnly'), ($1,$4,'readOnly')`, project.ID, reviewer, reader, restricted)
	check(t, err)
	readDigest, editDigest := sha256.Sum256([]byte(owner)), sha256.Sum256([]byte(owner+"edit"))
	_, err = db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_legacy_links (project_id,read_digest,edit_digest,sealed_tokens)
		VALUES ($1,$2,$3,$2)`, project.ID, readDigest[:], editDigest[:])
	check(t, err)
	_, err = db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_legacy_members (project_id,user_id) VALUES ($1,$2)`, project.ID, restricted)
	check(t, err)
	projectView, err := projectsService.OpenProject(ctx, owner, project.ID)
	check(t, err)
	if projectView.RootDocID == nil {
		t.Fatal("project did not have a document")
	}
	document := *projectView.RootDocID
	store := NewStore(db)
	name := Name(project.ID, document)
	check(t, store.Seed(ctx, name))
	_, state, err := store.ReadState(ctx, name)
	check(t, err)
	peer := ygo.NewDoc()
	check(t, ygo.ApplyUpdate(peer, state))
	text := ygo.NewText(peer, "latex")
	start := strings.Index(text.String(), "Introduction")
	anchor, err := crdt.CreateRange(text, start, start+len("Introduction"))
	check(t, err)
	threadID := kernel.NewObjectID()

	var events []string
	var reviewResults []CommitResult
	service := NewReviewService(db, store, ReviewEvents{
		PublishReview: func(_ context.Context, projectID, event string, args ...any) {
			if projectID != project.ID || len(args) == 0 {
				t.Fatalf("unexpected review event %s to %s", event, projectID)
			}
			events = append(events, event)
		},
		LockProject: projectsService.LockProjectEvents,
		PublishTracked: func(_ context.Context, projectID, documentID, actor string, result CommitResult) {
			if projectID != project.ID || documentID != document || actor != owner {
				t.Fatalf("unexpected review resolution scope %s %s %s", projectID, documentID, actor)
			}
			reviewResults = append(reviewResults, result)
		},
	})
	router := http.NewServeMux()
	service.Register(router)
	handler := identity.Middleware(router)
	request := func(method, route, token string, data any, status int) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(data)
		check(t, err)
		req := httptest.NewRequest(method, "/project/"+project.ID+route, strings.NewReader(string(body)))
		if token != "" {
			req.AddCookie(&http.Cookie{Name: "syntrofic_tex_session", Value: token})
		}
		req.Header.Set("Content-Type", "application/json")
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != status {
			t.Fatalf("%s %s: got %d expected %d: %s", method, route, out.Code, status, out.Body)
		}
		return out
	}
	path := "/thread/" + threadID + "/messages"
	input := commentInput{Content: "请在这里添加背景说明", Document: document, Anchor: &anchor}
	request("GET", "/threads", "", nil, 401)
	request("GET", "/threads", restrictedToken, nil, 404)
	request("POST", path, readToken, input, 403)
	invalid := crdt.Range{Start: "invalid", End: anchor.End}
	request("POST", path, reviewToken, commentInput{Content: "invalid", Document: document, Anchor: &invalid}, 409)
	request("POST", path, reviewToken, input, 204)
	request("POST", path, reviewToken, input, 204)
	request("POST", path, ownerToken, input, 409)
	if !slices.Equal(events, []string{"new-comment", "syntrofic-comment-anchor"}) {
		t.Fatalf("duplicate or missing events, got %v", events)
	}

	findRange := func(position int) {
		t.Helper()
		var items []documentRanges
		check(t, json.Unmarshal(request("GET", "/ranges", readToken, nil, 200).Body.Bytes(), &items))
		if len(items) != 1 || items[0].ID != document || len(items[0].Ranges.Comments) != 1 {
			t.Fatalf("comment anchor missing from project ranges: %+v", items)
		}
		current := items[0].Ranges.Comments[0]
		if current.Op.Position != position || current.Op.Content != "Introduction" || current.Op.ThreadID != threadID {
			t.Fatalf("got comment at %+v, want position %d", current.Op, position)
		}
	}
	findRange(start)
	change := peer.WriteTxn()
	check(t, text.Insert(change, 0, "前🧪"))
	change.Commit()
	_, err = store.Commit(ctx, name, owner, ygo.EncodeStateAsUpdate(peer))
	check(t, err)
	findRange(start + 3)

	request("POST", path, ownerToken, map[string]string{"content": "Received"}, 204)
	fetchThread := func() *reviewThread {
		t.Helper()
		var threads map[string]*reviewThread
		check(t, json.Unmarshal(request("GET", "/threads", readToken, nil, 200).Body.Bytes(), &threads))
		return threads[threadID]
	}
	thread := fetchThread()
	if len(thread.Messages) != 2 || thread.Messages[0].User.ID != reviewer || thread.Messages[1].User.ID != owner {
		t.Fatalf("expected one initial comment and a reply: %+v", thread)
	}
	reply := thread.Messages[1].ID
	request("POST", path+"/"+reply+"/edit", reviewToken, map[string]string{"content": "Not allowed"}, 404)
	request("POST", path+"/"+reply+"/edit", ownerToken, map[string]string{"content": "Edited reply"}, 204)
	if thread := fetchThread(); thread.Messages[1].Content != "Edited reply" || thread.Messages[1].Edited == nil {
		t.Fatalf("reply edit did not persist: %+v", thread)
	}
	action := "/doc/" + document + "/thread/" + threadID
	request("POST", action+"/resolve", reviewToken, nil, 204)
	if thread := fetchThread(); !thread.Resolved || thread.ResolvedBy.ID != reviewer {
		t.Fatalf("resolution did not persist: %+v", thread)
	}
	request("POST", action+"/reopen", ownerToken, nil, 204)
	if thread := fetchThread(); thread.Resolved {
		t.Fatalf("reopened thread was resolved: %+v", thread)
	}
	request("DELETE", path+"/"+reply, reviewToken, nil, 404)
	request("DELETE", action, ownerToken, nil, 204)
	if thread := fetchThread(); thread != nil {
		t.Fatal("deleted thread still visible")
	}

	request("POST", "/track_changes", reviewToken, map[string]any{"on_for": map[string]bool{reviewer: false}}, 403)
	request("POST", "/track_changes", ownerToken, map[string]any{"on_for": map[string]bool{owner: false, reviewer: false}}, 204)

	commit := func(actor string, apply func(*ygo.TransactionMut, *ygo.Text)) CommitResult {
		t.Helper()
		_, saved, err := store.ReadState(ctx, name)
		check(t, err)
		doc := ygo.NewDoc()
		check(t, ygo.ApplyUpdate(doc, saved))
		ytext := ygo.NewText(doc, "latex")
		var delta []byte
		doc.OnUpdate(func(update []byte, _ any) { delta = update })
		tx := doc.WriteTxn()
		apply(tx, ytext)
		tx.Commit()
		result, err := store.CommitEditorUpdate(ctx, name, actor, delta, EditorUpdateMode{})
		check(t, err)
		return result
	}
	replaceTitle := commit(reviewer, func(tx *ygo.TransactionMut, ytext *ygo.Text) {
		point := uint64(start + 3)
		check(t, ytext.Delete(tx, point, uint64(len("Introduction"))))
		check(t, ytext.Insert(tx, point, "中文🧪"))
	})
	if !replaceTitle.TrackedChanged || len(replaceTitle.Tracked) != 2 || !strings.Contains(replaceTitle.After, "中文🧪") {
		t.Fatalf("review-only edit did not create a visible change pair: %+v", replaceTitle)
	}
	findChanges := func() ReviewRanges {
		t.Helper()
		var rs []documentRanges
		check(t, json.Unmarshal(request("GET", "/ranges", readToken, nil, 200).Body.Bytes(), &rs))
		if len(rs) > 0 {
			return rs[0].Ranges
		}
		return noReviewRanges()
	}
	marks := findChanges().Changes
	if len(marks) != 2 || marks[0].Metadata.Author != reviewer || marks[1].Metadata.Author != reviewer {
		t.Fatalf("missing attributed tracked changes: %+v", marks)
	}
	ids := []string{marks[0].ID, marks[1].ID}
	reject := "/doc/" + document + "/changes/reject"
	request("POST", reject, reviewToken, map[string][]string{"change_ids": ids}, 403)
	request("POST", reject, ownerToken, map[string][]string{"change_ids": ids}, 204)
	if len(reviewResults) != 1 || !reviewResults[0].Changed || reviewResults[0].After != replaceTitle.Before || len(findChanges().Changes) != 0 {
		t.Fatalf("reject did not restore exact original source and remove all marks: %+v", reviewResults)
	}

	request("POST", "/track_changes", ownerToken, map[string]any{"on_for": map[string]bool{owner: true}}, 204)
	add := commit(owner, func(tx *ygo.TransactionMut, ytext *ygo.Text) {
		check(t, ytext.Insert(tx, uint64(len(utf16.Encode([]rune(ytext.String())))), "% 已核对"))
	})
	if len(add.Tracked) != 1 || add.Tracked[0].Metadata.Author != owner {
		t.Fatalf("tracking configuration did not apply to the editor: %+v", add)
	}
	_, err = db.ExecContext(ctx, `INSERT INTO syntrofic_tex.account_feature_overrides(user_id,track_changes) VALUES ($1,false)`, owner)
	check(t, err)
	request("POST", "/track_changes", ownerToken, map[string]any{"on_for": map[string]bool{owner: true, reviewer: true}}, 204)
	request("POST", "/track_changes", ownerToken, map[string]any{"on_for": map[string]bool{owner: true, reader: true}}, 403)
	request("POST", "/track_changes", ownerToken, map[string]any{"on_for_guests": true}, 403)
	if err := projectsService.WriteTextAtPath(ctx, owner, project.ID, "main.tex", false, true,
		func(before string) (string, error) { return before + "\nNew tracked suggestion", nil }, store.EditDocumentInTx); !errors.Is(err, projects.ErrTrackingDisabled) {
		t.Fatalf("explicit external tracked write with tracking disabled returned %v", err)
	}
	accept := "/doc/" + document + "/changes/accept"
	request("POST", accept, ownerToken, map[string][]string{"change_ids": {add.Tracked[0].ID}}, 204)
	if len(reviewResults) != 2 || reviewResults[1].Changed || len(findChanges().Changes) != 0 {
		t.Fatalf("accept should only remove the mark: %+v", reviewResults)
	}
	current, err := projectsService.ReadDocument(ctx, owner, project.ID, document)
	check(t, err)
	if current.Content != add.After {
		t.Fatalf("accept changed the saved text: %q", current.Content)
	}
	request("POST", "/track_changes", ownerToken, map[string]any{"on_for": map[string]bool{}}, 204)
	untracked := commit(owner, func(tx *ygo.TransactionMut, ytext *ygo.Text) {
		check(t, ytext.Insert(tx, 0, "% untracked\n"))
	})
	if untracked.TrackedChanged || len(findChanges().Changes) != 0 {
		t.Fatalf("effective project setting did not turn tracking off: %+v", untracked)
	}

	// Deleting the sole message on a thread cleans up the thread row and emits delete-thread.
	soleThreadID := kernel.NewObjectID()
	_, soleState, err := store.ReadState(ctx, name)
	check(t, err)
	soleDoc := ygo.NewDoc()
	check(t, ygo.ApplyUpdate(soleDoc, soleState))
	soleAnchor, err := crdt.CreateRange(ygo.NewText(soleDoc, "latex"), 0, 4)
	check(t, err)
	request("POST", "/thread/"+soleThreadID+"/messages", reviewToken,
		commentInput{Content: "Temporary note", Document: document, Anchor: &soleAnchor}, 204)
	var soleThreads struct {
		Thread *struct {
			Messages []reviewMessage `json:"messages"`
		}
	}
	var rawThreads map[string]json.RawMessage
	check(t, json.Unmarshal(request("GET", "/threads", readToken, nil, 200).Body.Bytes(), &rawThreads))
	if rawThreads[soleThreadID] == nil {
		t.Fatal("expected sole thread in /threads")
	}
	check(t, json.Unmarshal(rawThreads[soleThreadID], &soleThreads.Thread))
	if soleThreads.Thread == nil || len(soleThreads.Thread.Messages) != 1 {
		t.Fatalf("expected sole thread with 1 message: %+v", soleThreads.Thread)
	}
	events = nil
	request("DELETE", "/thread/"+soleThreadID+"/own-messages/"+soleThreads.Thread.Messages[0].ID, reviewToken, nil, 204)
	if !slices.Equal(events, []string{"delete-message", "delete-thread", "syntrofic-comment-anchor"}) {
		t.Fatalf("deleting last message emitted %v", events)
	}
	rawThreads = nil
	check(t, json.Unmarshal(request("GET", "/threads", readToken, nil, 200).Body.Bytes(), &rawThreads))
	if rawThreads[soleThreadID] != nil {
		t.Fatalf("empty thread remained in /threads: %s", rawThreads[soleThreadID])
	}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
