package projects

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/textproto"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

func TestProjectSharing(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_TEST_PROJECTS_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_PROJECTS_DATABASE_URL for the disposable PostgreSQL integration test")
	}
	ctx := t.Context()
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := postgres.Migrate(ctx, db, slog.Default()); err != nil {
		t.Fatal(err)
	}
	users := [5]string{id(), id(), id(), id(), id()}
	owner, invited, impostor, viewer, newcomer := users[0], users[1], users[2], users[3], users[4]
	for _, fixture := range []struct {
		id, email string
		verified  bool
	}{
		{owner, "owner@example.test", true}, {invited, "target@example.test", true},
		{impostor, "target@example.test", false}, {viewer, "viewer@example.test", true}, {newcomer, "new@example.test", true},
	} {
		_, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users(id,issuer,subject,email,email_verified)
			VALUES ($1,'http://localhost',$1,$2,$3)`, fixture.id, fixture.email, fixture.verified)
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, user := range users {
			_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, user)
			_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id=$1`, user)
		}
	})

	mailAddr, messages := localInvitationMail(t)
	service := New(db)
	var changes []MembershipChange
	key := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{37}, 32))
	if err := service.ConfigureSharing(key, InvitationMailConfig{
		Address: mailAddr, From: "sender@example.test", SiteURL: "http://localhost:44358",
	}, func(_ string, change MembershipChange) { changes = append(changes, change) }); err != nil {
		t.Fatal(err)
	}
	project, err := service.Create(ctx, owner, "共享 TeX 项目", "blank")
	if err != nil {
		t.Fatal(err)
	}
	other, err := service.Create(ctx, owner, "Unrelated project", "blank")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	service.Register(mux, func(r *http.Request) (string, bool) {
		user := r.Header.Get("Test-User")
		return user, user != ""
	})
	request := func(user, method, path, input string, status int, out any) []byte {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(input))
		r.Header.Set("Test-User", user)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s: got status %d instead of %d (%s)", method, w.Code, status, w.Body.String())
		}
		if out != nil {
			if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
		return w.Body.Bytes()
	}
	base := "/project/" + project.ID
	request(impostor, "POST", base+"/invite", `{"email":"target@example.test","privileges":"readOnly"}`, 403, nil)
	var invitation struct{ Invite ProjectInvite }
	request(owner, "POST", base+"/invite", `{"email":"TARGET@example.test","privileges":"readOnly"}`, 200, &invitation)
	oldURL := invitationPath(t, messages, "target@example.test", "共享 TeX 项目")
	request(owner, "POST", base+"/invite/"+invitation.Invite.ID+"/resend", "", 201, nil)
	inviteURL := invitationPath(t, messages, "target@example.test", "共享 TeX 项目")
	if oldURL == inviteURL {
		t.Fatal("resending did not replace the token")
	}
	request(invited, "POST", oldURL+"/accept", "", 404, nil)
	request(impostor, "POST", inviteURL+"/accept", "", 404, nil)
	request("", "POST", inviteURL+"/accept", "", 401, nil)
	preview, err := service.PreviewInvitation(ctx, invited, project.ID, inviteURL[strings.LastIndexByte(inviteURL, '/')+1:])
	if err != nil || preview.ProjectName != "共享 TeX 项目" {
		t.Fatalf("preview: %+v, %v", preview, err)
	}
	request(invited, "POST", inviteURL+"/accept", "", 204, nil)
	request(invited, "POST", inviteURL+"/accept", "", 404, nil)
	request(invited, "GET", base+"/invites", "", 403, nil)
	request(invited, "POST", base+"/doc", `{"name":"denied.tex"}`, 403, nil)
	request(invited, "POST", base+"/request-access", `{"privilegeLevel":"readAndWrite"}`, 204, nil)
	readProjectMail(t, messages, "owner@example.test", "requested editor access to 共享 TeX 项目")
	request(invited, "POST", base+"/request-access", `{"privilegeLevel":"readAndWrite"}`, 204, nil)
	assertNoProjectMail(t, messages)
	view, err := service.OpenProject(ctx, invited, project.ID)
	if err != nil || view.MyAccessRequest == nil || view.MyAccessRequest.PrivilegeLevel != "readAndWrite" || len(view.EditAccessRequests) != 0 {
		t.Fatalf("unexpected editing request: %+v, %v", view.MyAccessRequest, err)
	}
	request(invited, "GET", base+"/access-requests", "", 403, nil)
	request(owner, "DELETE", base+"/access-requests/"+invited, `{"notify":true}`, 204, nil)
	readProjectMail(t, messages, "target@example.test", "access to 共享 TeX 项目 was declined")
	request(owner, "DELETE", base+"/access-requests/"+invited, `{"notify":true}`, 204, nil)
	assertNoProjectMail(t, messages)
	request(invited, "POST", base+"/request-access", `{"privilegeLevel":"readAndWrite"}`, 204, nil)
	readProjectMail(t, messages, "owner@example.test", "requested editor access to 共享 TeX 项目")
	request(owner, "POST", base+"/access-requests/"+invited+"/grant", `{"privilegeLevel":"readAndWrite","notify":true}`, 204, nil)
	readProjectMail(t, messages, "target@example.test", "access request to 共享 TeX 项目 was granted")
	request(invited, "POST", base+"/doc", `{"name":"allowed.tex"}`, 200, nil)
	request(owner, "PUT", base+"/users/"+invited, `{"privilegeLevel":"review"}`, 204, nil)
	request(invited, "POST", base+"/doc", `{"name":"read-only-write.tex"}`, 403, nil)
	request(owner, "DELETE", base+"/users/"+invited, "", 204, nil)
	request(invited, "GET", base+"/entities", "", 403, nil)
	if changes[len(changes)-1].RevokedUser != invited {
		t.Fatal("removal did not publish the revoked user's ID")
	}
	if _, err := db.ExecContext(ctx, `UPDATE syntrofic_tex.project_mail_limits SET used=100 WHERE project_id=$1 AND kind='invite'`, project.ID); err != nil {
		t.Fatal(err)
	}
	request(owner, "POST", base+"/invite", `{"email":"target@example.test","privileges":"readOnly"}`, 429, nil)
	assertNoProjectMail(t, messages)
	if _, err := db.ExecContext(ctx, `UPDATE syntrofic_tex.project_mail_limits SET used=200 WHERE user_id=$1 AND kind='invite'`, owner); err != nil {
		t.Fatal(err)
	}
	request(owner, "POST", "/project/"+other.ID+"/invite", `{"email":"target@example.test","privileges":"readOnly"}`, 429, nil)
	assertNoProjectMail(t, messages)

	var link sharingLink
	request(owner, "GET", base+"/sharing-link", "", 404, nil)
	request(owner, "POST", base+"/sharing-link", `{"privileges":"readOnly"}`, 200, &link)
	if !validInviteToken(link.Token) || link.Privileges != "readOnly" {
		t.Fatalf("bad link response (role=%v)", link.Privileges)
	}
	linkBody, err := json.Marshal(tokenInput{link.Token})
	if err != nil {
		t.Fatal(err)
	}
	var validation linkValidation
	request(viewer, "POST", base+"/share/validate", string(linkBody), 200, &validation)
	if !validation.Valid || validation.Redirect || validation.ProjectName != "共享 TeX 项目" {
		t.Fatalf("bad link validation: %+v", validation)
	}
	request(viewer, "POST", "/project/"+other.ID+"/share", string(linkBody), 404, nil)
	request(viewer, "POST", base+"/share", string(linkBody), 204, nil)
	request(viewer, "POST", base+"/share", string(linkBody), 204, nil)
	request(viewer, "GET", base+"/sharing-link", "", 403, nil)
	request(owner, "POST", base+"/sharing-link", `{"privileges":false}`, 200, nil)
	request(newcomer, "POST", base+"/share", string(linkBody), 404, nil)
	request(viewer, "GET", base+"/entities", "", 200, nil)

	request(owner, "POST", base+"/settings/admin", `{"publicAccessLevel":"tokenBased"}`, 204, nil)
	var tokens legacyTokens
	request(owner, "GET", base+"/tokens", "", 200, &tokens)
	if !ValidLegacyShareToken(tokens.ReadOnly, true) || !ValidLegacyShareToken(tokens.ReadAndWrite, false) ||
		tokens.ReadOnlyHash != tokenHashPrefix(tokens.ReadOnly) || tokens.ReadAndWriteHash != tokenHashPrefix(tokens.ReadAndWrite) {
		t.Fatal("the original token paths or hash fragments are invalid")
	}
	var visible legacyTokens
	request(viewer, "GET", base+"/tokens", "", 200, &visible)
	if visible.ReadOnly != "" || visible.ReadAndWrite != "" {
		t.Fatal("direct members could see the legacy links")
	}
	readPath, editPath := "/read/"+tokens.ReadOnly+"/grant", "/"+tokens.ReadAndWrite+"/grant"
	var previewLegacy legacyGrant
	request(invited, "POST", readPath, `{"confirmedByUser":false}`, 200, &previewLegacy)
	if previewLegacy.RequireAccept == nil || previewLegacy.RequireAccept.ProjectName != "共享 TeX 项目" {
		t.Fatal("read-only link skipped the original confirmation screen")
	}
	request(invited, "GET", base+"/entities", "", 403, nil)
	var confirmed legacyGrant
	request(invited, "POST", readPath, `{"confirmedByUser":true}`, 200, &confirmed)
	if confirmed.TokenAccessGranted != "readOnly" || confirmed.Redirect != base {
		t.Fatal("original read-only link confirmation did not redirect")
	}
	view, err = service.OpenProject(ctx, invited, project.ID)
	if err != nil || !view.RestrictedTokenMember || view.PublicAccessLevel != "tokenBased" || view.Owner.Email != "" || len(view.Members) != 0 {
		t.Fatalf("restricted project data exposed collaborator details: %+v, %v", view.Owner, err)
	}
	request(invited, "GET", base+"/members", "", 403, nil)
	request(invited, "GET", base+"/tokens", "", 200, &visible)
	if visible.ReadOnly != tokens.ReadOnly || visible.ReadAndWrite != "" {
		t.Fatal("token viewer did not get only the original read-only link")
	}
	projects, err := service.dashboard(ctx, invited, dashboardQuery{})
	if err != nil || len(projects) != 1 || projects[0].Source != "token" || projects[0].Owner.Email != "" {
		t.Fatalf("restricted token dashboard did not redact project owner: %+v, %v", projects, err)
	}
	request(newcomer, "POST", editPath, `{"confirmedByUser":true}`, 200, nil)
	request(newcomer, "POST", base+"/doc", `{"name":"legacy-editor.tex"}`, 200, nil)
	request(owner, "POST", base+"/settings/admin", `{"publicAccessLevel":"private"}`, 204, nil)
	request(invited, "GET", base+"/entities", "", 403, nil)
	request(invited, "POST", readPath, `{"confirmedByUser":true}`, 404, nil)
	request(newcomer, "GET", base+"/entities", "", 200, nil)
	request(viewer, "GET", base+"/entities", "", 200, nil)

	request(owner, "POST", base+"/transfer-ownership", `{"user_id":"`+impostor+`"}`, 403, nil)
	request(owner, "POST", base+"/transfer-ownership", `{"user_id":"`+viewer+`"}`, 204, nil)
	request(owner, "GET", base+"/invites", "", 403, nil)
	request(viewer, "GET", base+"/invites", "", 200, nil)
	request(viewer, "POST", base+"/leave", "", 403, nil)
	request(owner, "POST", base+"/leave", "", 204, nil)
}

func localInvitationMail(t *testing.T) (string, <-chan []byte) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	messages := make(chan []byte, 4)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			captureSMTP(conn, messages)
		}
	}()
	return listener.Addr().String(), messages
}

func captureSMTP(conn net.Conn, messages chan<- []byte) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	reader := textproto.NewReader(bufio.NewReader(conn))
	_, _ = io.WriteString(conn, "220 localhost ESMTP\r\n")
	for {
		line, err := reader.ReadLine()
		if err != nil {
			return
		}
		switch command, _, _ := strings.Cut(line, " "); command {
		case "DATA":
			_, _ = io.WriteString(conn, "354 continue\r\n")
			message, err := reader.ReadDotBytes()
			if err != nil {
				return
			}
			messages <- message
			_, _ = io.WriteString(conn, "250 queued\r\n")
		case "QUIT":
			_, _ = io.WriteString(conn, "221 bye\r\n")
			return
		default:
			_, _ = io.WriteString(conn, "250 yes\r\n")
		}
	}
}

func invitationPath(t *testing.T, messages <-chan []byte, recipient, projectName string) string {
	t.Helper()
	content := readProjectMail(t, messages, recipient, projectName)
	_, path, ok := strings.Cut(content, "http://localhost:44358")
	if !ok || !strings.HasPrefix(path, "/project/") {
		t.Fatal("invitation omitted the configured link origin")
	}
	return strings.TrimSpace(path)
}

func readProjectMail(t *testing.T, messages <-chan []byte, recipient, phrase string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	select {
	case raw := <-messages:
		message, err := mail.ReadMessage(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(quotedprintable.NewReader(message.Body))
		if err != nil || message.Header.Get("To") != recipient || !strings.Contains(string(content), phrase) {
			t.Fatalf("incorrect project email SMTP content: %v", err)
		}
		return string(content)
	case <-ctx.Done():
		t.Fatal("invite was not sent to the local SMTP sink")
	}
	return ""
}

func assertNoProjectMail(t *testing.T, messages <-chan []byte) {
	t.Helper()
	select {
	case <-messages:
		t.Fatal("unexpected message at the local SMTP sink")
	default:
	}
}
