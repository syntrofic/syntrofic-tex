package annotations

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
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
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/anchors"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestReviewCommentRemainsAnchoredAfterConcurrentTextEdits(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_REVIEW_TEST_DATABASE_URL")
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
		encode(w, map[string]string{
			"issuer": issuer, "authorization_endpoint": issuer + "/authorize",
			"token_endpoint": issuer + "/token", "jwks_uri": issuer + "/jwks",
		})
	}))
	defer discovery.Close()
	identity, err := auth.New(ctx, db, auth.Config{
		Issuer: discovery.URL, ClientID: "test-review", ClientSecret: "fixture",
		RedirectURL: "http://127.0.0.1:8080/auth/callback",
	})
	check(t, err)
	seed := func(name string) (id, token string) {
		id = newID()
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
	store := collaboration.NewStore(db)
	name := collaboration.Name(project.ID, document)
	check(t, store.Seed(ctx, name))
	_, state, err := store.ReadState(ctx, name)
	check(t, err)
	peer := ygo.NewDoc()
	check(t, ygo.ApplyUpdate(peer, state))
	text := ygo.NewText(peer, "latex")
	start := strings.Index(text.String(), "Introduction")
	anchor, err := anchors.Create(text, start, start+len("Introduction"))
	check(t, err)
	threadID := newID()

	var events []string
	service := New(db, func(_ context.Context, projectID, event string, args ...any) {
		if projectID != project.ID || len(args) == 0 {
			t.Fatalf("unexpected review event %s to %s", event, projectID)
		}
		events = append(events, event)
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
	invalid := anchors.Range{Start: "invalid", End: anchor.End}
	request("POST", path, reviewToken, commentInput{Content: "invalid", Document: document, Anchor: &invalid}, 409)
	request("POST", path, reviewToken, input, 204)
	request("POST", path, reviewToken, input, 204)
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
	fetchThread := func() *thread {
		t.Helper()
		var threads map[string]*thread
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
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
