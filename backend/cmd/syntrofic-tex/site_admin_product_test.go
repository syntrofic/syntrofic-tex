package main

import (
	"context"
	"encoding/json"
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

	"github.com/coder/websocket"
	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestProductSiteAdminControls(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_SITE_CONTROLS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set the disposable local site controls database")
	}
	ctx := t.Context()
	configureProductTestOIDC(t)
	artifacts := os.Getenv("SYNTROFIC_TEX_SITE_CONTROLS_TEST_FRONTEND_DIR")
	t.Setenv("SYNTROFIC_TEX_FRONTEND_DIR", artifacts)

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
	operator := createProductTestUser(t, db, "Local site operator")
	editor := createProductTestUser(t, db, "Local editor")
	t.Setenv("SYNTROFIC_TEX_ADMIN_USER_IDS", operator.id)
	defer func() {
		_, _ = db.Exec(`UPDATE syntrofic_tex.site_editor_state SET editor_open=true WHERE singleton`)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.system_messages`)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.admin_audit_entries WHERE initiator_id=$1`, operator.id)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, editor.id)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id IN ($1,$2)`, operator.id, editor.id)
	}()
	store := projects.New(db)
	project, err := store.Create(ctx, editor.id, "Site controls local fixture", "blank")
	if err != nil {
		t.Fatal(err)
	}
	projectView, err := store.OpenProject(ctx, editor.id, project.ID)
	if err != nil || projectView.RootDocID == nil {
		t.Fatalf("document fixture: %v", err)
	}
	routeServer, err := newProduct(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProduct(routeServer)
	connections := httpapp.NewConnTracker()
	socketServer, err := newProduct(httpapp.WithConnTracker(ctx, connections), db)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProduct(socketServer)
	remote := httptest.NewUnstartedServer(socketServer)
	remote.Config.ConnState = connections.ConnState
	remote.Start()
	defer remote.Close()

	request := func(app http.Handler, method, path string, user productTestUser, contentType, value string, includeCSRF bool) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(value))
		r.Header.Set("Accept", "application/json")
		if contentType != "" {
			r.Header.Set("Content-Type", contentType)
		}
		if user.session != "" {
			r.AddCookie(&http.Cookie{Name: "syntrofic_tex_session", Value: user.session})
		}
		if includeCSRF {
			r.Header.Set("X-CSRF-Token", user.csrf)
		}
		out := httptest.NewRecorder()
		app.ServeHTTP(out, r)
		return out
	}
	expect := func(response *httptest.ResponseRecorder, wanted int, bodyText string) {
		t.Helper()
		if response.Code != wanted || !strings.Contains(response.Body.String(), bodyText) {
			t.Fatalf("HTTP response %d %s, want %d with %q", response.Code, response.Body.String(), wanted, bodyText)
		}
	}
	post := func(path string, user productTestUser, body string) *httptest.ResponseRecorder {
		t.Helper()
		return request(routeServer, http.MethodPost, path, user, "application/json", body, true)
	}
	expect(post("/admin/messages", editor, `{"content":"ordinary access denied"}`), 403, "")
	expect(post("/admin/messages", operator, `{}`), 400, "")
	expect(request(routeServer, http.MethodPost, "/admin/openEditor", operator, "application/json", "{}", false), 403, "")
	form := url.Values{"content": {"Local site bulletin 文档"}, "_csrf": {operator.csrf}}
	notice := request(routeServer, http.MethodPost, "/admin/messages", operator, "application/x-www-form-urlencoded", form.Encode(), false)
	expect(notice, 302, "")
	if notice.Header().Get("Location") != "/admin#system-messages" {
		t.Fatal("announcement did not return to its original admin tab")
	}
	expect(request(socketServer, http.MethodGet, "/system/messages", editor, "", "", false), 200, "Local site bulletin 文档")
	expect(request(socketServer, http.MethodGet, "/system/messages", productTestUser{}, "", "", false), 200, "[]")
	expect(post("/admin/messages/clear", operator, `{}`), 302, "")
	expect(request(socketServer, http.MethodGet, "/system/messages", editor, "", "", false), 200, "[]")

	handshakeRoute := "/socket.io/1/?projectId=" + project.ID
	connect := func() *websocket.Conn {
		t.Helper()
		ticket := request(socketServer, http.MethodGet, handshakeRoute, editor, "", "", false)
		expect(ticket, 200, "websocket")
		id, _, _ := strings.Cut(ticket.Body.String(), ":")
		options := &websocket.DialOptions{HTTPHeader: http.Header{"Cookie": {"syntrofic_tex_session=" + editor.session}}}
		connectCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		conn, _, err := websocket.Dial(connectCtx, "ws"+strings.TrimPrefix(remote.URL, "http")+"/socket.io/1/websocket/"+id, options)
		if err != nil {
			t.Fatal(err)
		}
		if _, first, err := conn.Read(connectCtx); err != nil || string(first) != "1::" {
			t.Fatalf("editor socket start: %q %v", first, err)
		}
		if _, joined, err := conn.Read(connectCtx); err != nil || !strings.Contains(string(joined), "joinProjectResponse") {
			t.Fatalf("editor socket join: %q %v", joined, err)
		}
		return conn
	}
	joinDocument := func(conn *websocket.Conn) {
		t.Helper()
		frame := `5:1+::{"name":"joinDoc","args":["` + *projectView.RootDocID + `"]}`
		socketCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		if err := conn.Write(socketCtx, websocket.MessageText, []byte(frame)); err != nil {
			t.Fatal(err)
		}
		_, reply, err := conn.Read(socketCtx)
		if err != nil || !strings.HasPrefix(string(reply), "6:::1+[null,") {
			t.Fatalf("live editor document read: %q %v", reply, err)
		}
	}
	beforeClose := connect()
	defer beforeClose.CloseNow()
	if groups := connections.Snapshot(0); len(groups) < 3 || groups[0].Total != 0 || groups[2].Total < 1 {
		t.Fatalf("hijacked editor socket appeared in HTTP counts, or fixture identity socket is missing: %+v", groups)
	}
	expect(post("/admin/closeEditor", operator, `{"notAField":true}`), 400, "")
	closed := post("/admin/closeEditor", operator, "{}")
	expect(closed, 302, "")
	if closed.Header().Get("Location") != "/admin#open-close-editor" {
		t.Fatal("closed editor did not return to the editor admin tab")
	}
	expect(request(socketServer, http.MethodGet, handshakeRoute, editor, "", "", false), 503, "maintenance")
	expect(request(socketServer, http.MethodGet, "/status", productTestUser{}, "", "", false), 200, "web editor is closed (web)")
	expect(request(socketServer, http.MethodGet, "/login", productTestUser{}, "", "", false), 503, "maintenance")
	expect(request(socketServer, http.MethodGet, "/login?redir=%2Fadmin", productTestUser{}, "", "", false), 302, "")
	if artifacts != "" {
		expect(request(socketServer, http.MethodGet, "/admin", operator, "", "", false), 200, "System Admin")
		expect(request(socketServer, http.MethodGet, "/admin", editor, "", "", false), 403, "")
	}
	joinDocument(beforeClose)

	expect(post("/admin/disconnectAllUsers?delay=not-a-number", operator, "{}"), 400, "")
	expect(post("/admin/disconnectAllUsers?delay=1", operator, "{}"), 302, "")
	eventCtx, cancelEvent := context.WithTimeout(ctx, 5*time.Second)
	defer cancelEvent()
	_, frame, err := beforeClose.Read(eventCtx)
	if err != nil || !strings.HasPrefix(string(frame), "5:::") {
		t.Fatalf("remote process did not notify existing editor: %q %v", frame, err)
	}
	var event struct {
		Name string
		Args []json.RawMessage
	}
	if err := json.Unmarshal(frame[4:], &event); err != nil || event.Name != "forceDisconnect" || len(event.Args) != 2 {
		t.Fatalf("original forceDisconnect frame: %s %v", frame, err)
	}
	var countdown float64
	if !strings.Contains(string(event.Args[0]), "Please refresh the page to continue.") ||
		json.Unmarshal(event.Args[1], &countdown) != nil || countdown <= 0 || countdown > 1 {
		t.Fatalf("remote process did not preserve the notice and remaining delay: %s", frame)
	}
	if _, message, err := beforeClose.Read(eventCtx); err == nil || eventCtx.Err() != nil {
		t.Fatalf("remote socket did not close at the deadline: %q %v", message, err)
	}
	expect(post("/admin/openEditor", operator, "{}"), 302, "")
	expect(request(socketServer, http.MethodGet, "/status", productTestUser{}, "", "", false), 200, "web is alive (web)")
	afterOpen := connect()
	defer afterOpen.CloseNow()
	joinDocument(afterOpen)
	// A restored connection must survive another process's poll of an old command.
	time.Sleep(650 * time.Millisecond)
	joinDocument(afterOpen)
	audit := request(socketServer, http.MethodGet, "/admin/user/"+operator.id+"/audit-log/list?operation=disconnect-editors", operator, "", "", false)
	expect(audit, 200, `"delayMs":1000`)

	if artifacts != "" && os.Getenv("SYNTROFIC_TEX_CHROME") != "" {
		browserSiteControls(t, remote.URL, project.ID, operator)
	}
}

func browserSiteControls(t *testing.T, serverURL, projectID string, operator productTestUser) {
	t.Helper()
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "node", filepath.Join(root, "backend", "frontend", "test-site-admin.cjs"),
		filepath.Join(root, "prototypes", "collaboration", "node_modules", "playwright-core"),
		os.Getenv("SYNTROFIC_TEX_CHROME"), serverURL, projectID)
	cmd.Env = append(os.Environ(), "SYNTROFIC_TEX_SITE_CONTROLS_TEST_SESSION="+operator.session)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("original site admin Chrome: %v\n%s", err, output)
	}
}
