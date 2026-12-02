package projects

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

func TestProjectGuestLinkScopeAndRevocation(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_TEST_GUEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_GUEST_DATABASE_URL to a disposable local PostgreSQL database")
	}
	ctx := t.Context()
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := postgres.Migrate(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	owner := id()
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users(id,issuer,subject) VALUES ($1,'guest-test',$1)`, owner); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, owner)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id=$1`, owner)
	})
	s := New(db)
	var guestChanges int
	if err := s.ConfigureSharing(newInviteToken(), InvitationMailConfig{}, func(_ string, change MembershipChange) {
		if change.GuestsChanged {
			guestChanges++
		}
	}); err != nil {
		t.Fatal(err)
	}
	project, err := s.Create(ctx, owner, "Guest fixture", "blank")
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.Create(ctx, owner, "Guest scope fixture", "blank")
	if err != nil {
		t.Fatal(err)
	}
	projectView, err := s.OpenProject(ctx, owner, project.ID)
	if err != nil || projectView.RootDocID == nil {
		t.Fatalf("fixture root: %v", err)
	}
	otherView, err := s.OpenProject(ctx, owner, other.ID)
	if err != nil || otherView.RootDocID == nil {
		t.Fatalf("outside fixture root: %v", err)
	}
	newHandler := func() http.Handler {
		mux := http.NewServeMux()
		s.Register(mux, func(r *http.Request) (string, bool) {
			if r.Header.Get("X-Test-Owner") == owner {
				return owner, true
			}
			return "", false
		})
		mux.HandleFunc("GET /project/{projectID}/guest-test", func(w http.ResponseWriter, r *http.Request) {
			if _, signedIn := auth.UserID(r.Context()); signedIn {
				t.Error("guest took on signed-in account scope")
			}
			guest, ok := auth.ProjectGuestFor(r.Context(), r.PathValue("projectID"))
			if !ok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("X-Guest-Role", guest.Role)
			w.Header().Set("X-CSRF-Test", auth.CSRFToken(r.Context()))
			w.WriteHeader(http.StatusNoContent)
		})
		return s.GuestMiddleware(httpapp.ProtectSessionWrites(func(r *http.Request) string { return auth.CSRFToken(r.Context()) }, mux))
	}
	handler := newHandler()
	send := func(method, path, body string, cookie *http.Cookie, csrf, fetchSite string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if cookie != nil {
			r.AddCookie(cookie)
		}
		if csrf != "" {
			r.Header.Set("X-CSRF-Token", csrf)
		}
		if fetchSite != "" {
			r.Header.Set("Sec-Fetch-Site", fetchSite)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: status %d, want %d (%s)", method, r.URL.Path, w.Code, status, w.Body.String())
		}
		return w
	}
	base := "/project/" + project.ID
	workspaceDoc := base + "/doc/" + *projectView.RootDocID + "/download"
	otherDoc := "/project/" + other.ID + "/doc/" + *otherView.RootDocID + "/download"
	link, err := s.setSharingLink(ctx, owner, project.ID, "readAndWrite")
	if err != nil {
		t.Fatal(err)
	}
	payload := `{"token":"` + link.Token + `"}`
	invalid := send("POST", "/project/"+other.ID+"/share/validate", payload, nil, "", "", 200)
	if len(invalid.Result().Cookies()) != 0 || !strings.Contains(invalid.Body.String(), `"valid":false`) {
		t.Fatal("a reusable link for a different project was accepted")
	}
	send("POST", base+"/share/validate", payload, nil, "", "cross-site", 403)
	response := send("POST", base+"/share/validate", payload, nil, "", "same-origin", 200)
	issued := response.Result().Cookies()
	if len(issued) != 1 || !issued[0].HttpOnly || issued[0].SameSite != http.SameSiteLaxMode || issued[0].Path != "/" {
		t.Fatal("grant did not set the expected project guest cookie")
	}
	viewer := issued[0]
	guestInfo := send("GET", base+"/guest-test", "", viewer, "", "", 204)
	csrf := guestInfo.Header().Get("X-CSRF-Test")
	if csrf == "" || guestInfo.Header().Get("X-Guest-Role") != "readOnly" {
		t.Fatal("modern link must grant guest read-only access even when its signed-in role is editor")
	}
	send("GET", workspaceDoc, "", viewer, "", "", 200)
	send("GET", otherDoc, "", viewer, "", "", 401)
	rebound := *viewer
	rebound.Name = s.guestCookieName(other.ID)
	send("GET", otherDoc, "", &rebound, "", "", 401)
	send("GET", base+"/members", "", viewer, "", "", 401)
	send("POST", base+"/doc", `{"name":"denied.tex"}`, viewer, csrf, "", 403)
	send("POST", "/api/project", "{}", viewer, "", "", 401)
	send("GET", "/user/projects", "", viewer, "", "", 401)
	projectView, err = s.OpenProject(ctx, owner, project.ID)
	if err != nil || len(projectView.Members) != 0 {
		t.Fatalf("guest appeared in the normal membership list: %v", err)
	}
	if _, err := s.setSharingLink(ctx, owner, project.ID, ""); err != nil || guestChanges != 1 {
		t.Fatalf("owner link disable failed to notify sockets: %v", err)
	}
	send("GET", workspaceDoc, "", viewer, "", "", 401)

	if err := s.setLegacySharing(ctx, owner, project.ID, "tokenBased"); err != nil {
		t.Fatal(err)
	}
	tokens, err := s.legacyTokens(ctx, owner, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	readLink, editLink := "/read/"+tokens.ReadOnly+"/grant", "/"+tokens.ReadAndWrite+"/grant"
	read := send("POST", readLink, `{"confirmedByUser":false}`, nil, "", "", 200)
	if !strings.Contains(read.Body.String(), `"grantAnonymousAccess":"readOnly"`) || len(read.Result().Cookies()) != 1 {
		t.Fatal("legacy read link did not auto-grant a guest session")
	}
	legacyViewer := read.Result().Cookies()[0]
	send("GET", workspaceDoc, "", legacyViewer, "", "", 200)
	write := send("POST", editLink, `{"confirmedByUser":false}`, nil, "", "", 200)
	var gated legacyGrant
	if err := json.Unmarshal(write.Body.Bytes(), &gated); err != nil || !gated.AnonWriteAccessDenied || !strings.HasPrefix(gated.Redirect, "/login?") || len(write.Result().Cookies()) != 0 {
		t.Fatal("default legacy edit link should retain the login requirement")
	}
	s.ConfigureGuestSharing(false, true)
	handler = newHandler()
	write = send("POST", editLink, `{"confirmedByUser":false}`, nil, "", "", 200)
	if !strings.Contains(write.Body.String(), `"grantAnonymousAccess":"readAndWrite"`) || len(write.Result().Cookies()) != 1 {
		t.Fatal("explicit anonymous edit setting did not grant editing")
	}
	legacyWriter := write.Result().Cookies()[0]
	writeScope := send("GET", base+"/guest-test", "", legacyWriter, "", "", 204)
	writeCSRF := writeScope.Header().Get("X-CSRF-Test")
	send("POST", base+"/doc", `{"name":"guest-edit.tex"}`, legacyWriter, "", "", 403)
	send("POST", base+"/doc", `{"name":"guest-edit.tex"}`, legacyWriter, writeCSRF, "", 200)
	send("POST", base+"/settings/admin", `{"publicAccessLevel":"private"}`, legacyWriter, writeCSRF, "", 401)
	send("POST", "/project/"+other.ID+"/doc", `{"name":"wrong.tex"}`, legacyWriter, writeCSRF, "", 401)

	if _, err := db.ExecContext(ctx, `UPDATE syntrofic_tex.project_guest_grants SET expires_at=CURRENT_TIMESTAMP-INTERVAL '1 second'
		WHERE project_id=$1 AND link_kind='legacy-read'`, project.ID); err != nil {
		t.Fatal(err)
	}
	send("GET", workspaceDoc, "", legacyViewer, "", "", 401)
	if err := s.setLegacySharing(ctx, owner, project.ID, "private"); err != nil {
		t.Fatal(err)
	}
	send("GET", workspaceDoc, "", legacyWriter, "", "", 401)
	send("GET", workspaceDoc, "", legacyViewer, "", "", 401)
}
