package projectmcp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/annotations"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/textops"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestReviewToolsOverMCP(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_TEST_MCP_REVIEW_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("set the disposable PostgreSQL MCP review database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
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
	seed := func(name string) string {
		t.Helper()
		var raw [12]byte
		_, err := rand.Read(raw[:])
		check(err)
		id := hex.EncodeToString(raw[:])
		_, err = db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users(id,issuer,subject,first_name,email)
			VALUES($1,'mcp-review-fixture',$1,$2,$3)`, id, name, strings.ToLower(name)+"@fixture.test")
		check(err)
		return id
	}
	owner := seed("Owner")
	reviewer := seed("Reviewer")
	reader := seed("Reader")
	restricted := seed("Restricted")
	projectService := projects.New(db)
	project, err := projectService.Create(ctx, owner, "Review fixture", "blank")
	check(err)
	defer func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE id=$1`, project.ID)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id IN ($1,$2,$3,$4)`, owner, reviewer, reader, restricted)
	}()
	view, err := projectService.OpenProject(ctx, owner, project.ID)
	check(err)
	if view.RootDocID == nil {
		t.Fatal("fixture main document missing")
	}
	docID := *view.RootDocID
	_, err = db.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_members (project_id,user_id,role)
		VALUES ($1,$2,'review'),($1,$3,'readOnly'),($1,$4,'readOnly')`, project.ID, reviewer, reader, restricted)
	check(err)
	var readDigest, editDigest [32]byte
	_, err = rand.Read(readDigest[:])
	check(err)
	_, err = rand.Read(editDigest[:])
	check(err)
	_, err = db.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_legacy_links(project_id,read_digest,edit_digest,sealed_tokens)
		VALUES ($1,$2,$3,$2)`, project.ID, readDigest[:], editDigest[:])
	check(err)
	_, err = db.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_legacy_members(project_id,user_id) VALUES ($1,$2)`, project.ID, restricted)
	check(err)
	const initial = "Intro 🙂 text / repeat text"
	_, err = db.ExecContext(ctx, `UPDATE syntrofic_tex.project_entries SET body=$3 WHERE (project_id,id)=($1,$2)`, project.ID, docID, initial)
	check(err)
	var eventLock sync.Mutex
	var events []string
	record := func(_ context.Context, _ string, event string, _ ...any) {
		eventLock.Lock()
		defer eventLock.Unlock()
		events = append(events, event)
	}
	review := annotations.New(db, record)
	documents := collaboration.NewStore(db)
	var changesPublished, textUpdatesPublished int
	review.SetTrackedChanges(documents, projectService.LockProjectEvents,
		func(_ context.Context, _, _, _ string, result collaboration.CommitResult) {
			eventLock.Lock()
			defer eventLock.Unlock()
			if result.TrackedChanged {
				changesPublished++
			}
			if result.Changed && len(result.Update) != 0 {
				textUpdatesPublished++
			}
		})
	service := &Service{db: db, review: review}
	server := mcp.NewServer(&mcp.Implementation{Name: "review-fixture", Version: "1"}, nil)
	service.addReviewTools(server)
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true,
	})
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := r.Header.Get("X-Review-Tool-Fixture-User")
		role, isRestricted, err := projectService.ProjectRole(r.Context(), user, project.ID)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		identity := actor{UserID: user, ProjectID: project.ID, Role: role, Restricted: isRestricted, service: service}
		handler.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), actorKey{}, identity)))
	}))
	defer endpoint.Close()
	open := func(user string) *mcp.ClientSession {
		t.Helper()
		client := mcp.NewClient(&mcp.Implementation{Name: "review-tool-fixture", Version: "1"}, nil)
		httpClient := &http.Client{Transport: reviewFixtureTransport{base: endpoint.Client().Transport, account: user}}
		session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: endpoint.URL,
			HTTPClient: httpClient, DisableStandaloneSSE: true}, nil)
		check(err)
		t.Cleanup(func() { _ = session.Close() })
		return session
	}
	ownerSession, reviewerSession, readerSession, restrictedSession := open(owner), open(reviewer), open(reader), open(restricted)
	tools, err := ownerSession.ListTools(ctx, nil)
	check(err)
	if len(tools.Tools) != 10 {
		t.Fatalf("got %d review tools, want 10", len(tools.Tools))
	}
	call := func(session *mcp.ClientSession, tool string, args map[string]any, fail bool) string {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		check(err)
		if result.IsError != fail || len(result.Content) != 1 {
			t.Fatalf("%s: unexpected result status or content %#v", tool, result)
		}
		text, ok := result.Content[0].(*mcp.TextContent)
		if !ok {
			t.Fatalf("%s: expected MCP text content", tool)
		}
		return text.Text
	}
	call(restrictedSession, "list_comments", nil, true)
	call(restrictedSession, "list_tracked_changes", nil, true)
	for tool, wantMsg := range map[string]struct {
		args map[string]any
		want string
	}{
		"add_comment":            {map[string]any{"path": "main.tex", "text": "text", "content": "x"}, "cannot comment"},
		"reply_to_comment":       {map[string]any{"threadId": "missing", "content": "x"}, "cannot comment"},
		"edit_comment_message":   {map[string]any{"threadId": "missing", "messageId": "m1", "content": "x"}, "only edit your own"},
		"delete_comment_message": {map[string]any{"threadId": "missing", "messageId": "m1"}, "cannot delete"},
		"resolve_comment":        {map[string]any{"threadId": "missing"}, "cannot resolve or reopen"},
		"accept_tracked_changes": {map[string]any{"ids": []string{"c1"}}, "cannot accept tracked changes"},
	} {
		if msg := call(restrictedSession, tool, wantMsg.args, true); !strings.Contains(msg, wantMsg.want) {
			t.Fatalf("restricted %s returned %q, want substring %q", tool, msg, wantMsg.want)
		}
	}
	call(readerSession, "add_comment", map[string]any{"path": "main.tex", "text": "text", "content": "Test"}, true)
	errorText := call(ownerSession, "add_comment", map[string]any{"path": "main.tex", "text": "text", "content": "Ambiguous"}, true)
	if !strings.Contains(errorText, "more than once") {
		t.Fatal("shallow comment selection did not require unique context")
	}
	var thread struct{ ThreadID string }
	check(json.Unmarshal([]byte(call(ownerSession, "add_comment", map[string]any{
		"path": "main.tex", "text": "text", "context": "🙂 text", "content": "First comment",
	}, false)), &thread))
	threadArg := map[string]any{"threadId": thread.ThreadID}
	call(reviewerSession, "reply_to_comment", map[string]any{"threadId": thread.ThreadID, "content": "Reviewer reply"}, false)
	readComments := func(session *mcp.ClientSession, resolved bool) []commentResult {
		t.Helper()
		var result []commentResult
		check(json.Unmarshal([]byte(call(session, "list_comments", map[string]any{"includeResolved": resolved}, false)), &result))
		return result
	}
	list := readComments(readerSession, false)
	if len(list) != 1 || list[0].Text != "text" || list[0].File == nil || *list[0].File != "main.tex" ||
		len(list[0].Messages) != 2 || list[0].Messages[0].Author == nil || *list[0].Messages[0].Author != "Owner <owner@fixture.test>" {
		t.Fatal("MCP comment output did not preserve selection, file, message ordering, or author")
	}
	first, reply := list[0].Messages[0], list[0].Messages[1]
	call(reviewerSession, "edit_comment_message", map[string]any{"threadId": thread.ThreadID, "messageId": first.ID, "content": "Unauthorized"}, true)
	call(reviewerSession, "edit_comment_message", map[string]any{"threadId": thread.ThreadID, "messageId": reply.ID, "content": "Updated reply"}, false)
	call(reviewerSession, "resolve_comment", threadArg, true)
	call(ownerSession, "resolve_comment", threadArg, false)
	if len(readComments(ownerSession, false)) != 0 || len(readComments(ownerSession, true)) != 1 {
		t.Fatal("resolved comments did not respect includeResolved")
	}
	call(ownerSession, "reopen_comment", threadArg, false)
	call(reviewerSession, "delete_comment_message", map[string]any{"threadId": thread.ThreadID, "messageId": reply.ID}, false)
	if response := call(ownerSession, "delete_comment_message", map[string]any{"threadId": thread.ThreadID, "messageId": first.ID}, false); response != "Deleted the comment." {
		t.Fatal("deleting the first message did not delete the whole thread")
	}

	_, err = db.ExecContext(ctx, `INSERT INTO syntrofic_tex.review_tracking_settings(project_id,enabled)
		VALUES($1,jsonb_build_object($2::text,true))`, project.ID, owner)
	check(err)
	name := collaboration.Name(project.ID, docID)
	added := "draft "
	version, _, err := documents.ReadState(ctx, name)
	check(err)
	afterInsert, err := documents.CommitTextOperations(ctx, name, owner, version, []textops.Operation{{Position: 0, Insert: &added}})
	check(err)
	getChanges := func() []changeResult {
		t.Helper()
		var result []changeResult
		check(json.Unmarshal([]byte(call(readerSession, "list_tracked_changes", nil, false)), &result))
		return result
	}
	changes := getChanges()
	if len(changes) != 1 || changes[0].Text != added || changes[0].Type != "insert" {
		t.Fatal("MCP did not return the pending insertion")
	}
	ids := map[string]any{"ids": []string{changes[0].ID}}
	call(reviewerSession, "accept_tracked_changes", ids, true)
	call(ownerSession, "accept_tracked_changes", map[string]any{"ids": []string{changes[0].ID, docID}}, true)
	if len(getChanges()) != 1 {
		t.Fatal("a batch with an unknown ID applied valid changes")
	}
	call(ownerSession, "accept_tracked_changes", ids, false)
	checkInserted, err := projectService.ReadDocument(ctx, owner, project.ID, docID)
	check(err)
	if checkInserted.Content != added+initial || len(getChanges()) != 0 {
		t.Fatal("accepting a change modified content or left it pending")
	}
	_, err = documents.CommitTextOperations(ctx, name, owner, afterInsert.Version, []textops.Operation{{Position: 0, Delete: &added}})
	check(err)
	changes = getChanges()
	if len(changes) != 1 || changes[0].Text != added || changes[0].Type != "delete" {
		t.Fatal("MCP did not return the pending deletion")
	}
	call(ownerSession, "reject_tracked_changes", map[string]any{"ids": []string{changes[0].ID}}, false)
	checkRestored, err := projectService.ReadDocument(ctx, owner, project.ID, docID)
	check(err)
	if checkRestored.Content != added+initial || len(getChanges()) != 0 {
		t.Fatal("rejecting a change did not restore the source")
	}
	eventLock.Lock()
	defer eventLock.Unlock()
	if changesPublished != 2 || textUpdatesPublished != 1 {
		t.Fatal("accept or reject did not publish the original tracked and document updates")
	}
	for _, event := range []string{"new-comment", "syntrofic-comment-anchor", "edit-message", "resolve-thread", "reopen-thread", "delete-thread", "accept-changes"} {
		if !slices.Contains(events, event) {
			t.Fatalf("the original editor event %q was not emitted", event)
		}
	}
}

type reviewFixtureTransport struct {
	base    http.RoundTripper
	account string
}

func (t reviewFixtureTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	clone := request.Clone(request.Context())
	clone.Header.Set("X-Review-Tool-Fixture-User", t.account)
	return t.base.RoundTrip(clone)
}
