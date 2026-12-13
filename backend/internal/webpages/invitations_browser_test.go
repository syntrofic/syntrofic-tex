package webpages

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestBuiltInvitationsInBrowser(t *testing.T) {
	dsn, chrome := os.Getenv("SYNTROFIC_TEX_TEST_PROJECTS_DATABASE_URL"), os.Getenv("SYNTROFIC_TEX_CHROME")
	if dsn == "" || chrome == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_PROJECTS_DATABASE_URL and SYNTROFIC_TEX_CHROME to run the upstream invite pages")
	}
	rootDir, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	frontend := filepath.Join(rootDir, "backend", "frontend")
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()
	if err := postgres.Migrate(ctx, db, slog.Default()); err != nil {
		t.Fatal(err)
	}
	users := make(map[string]User)
	addUser := func(email string) string {
		t.Helper()
		var raw [12]byte
		rand.Read(raw[:])
		id := hex.EncodeToString(raw[:])
		_, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users(id,issuer,subject,email,email_verified)
			VALUES ($1,'http://localhost',$1,$2,true)`, id, email)
		if err != nil {
			t.Fatal(err)
		}
		users[id] = User{ID: id, Email: email}
		t.Cleanup(func() {
			_, _ = db.ExecContext(context.Background(), `DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, id)
			_, _ = db.ExecContext(context.Background(), `DELETE FROM syntrofic_tex.users WHERE id=$1`, id)
		})
		return id
	}
	owner, recipient, viewer := addUser("local-owner@example.test"), addUser("local-invite@example.test"), addUser("local-share@example.test")
	legacyUser := addUser("local-legacy@example.test")
	projectService := projects.New(db)
	if err := projectService.ConfigureSharing(base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32)), projects.InvitationMailConfig{}, nil); err != nil {
		t.Fatal(err)
	}
	const projectName = `"项目" & Sharing`
	project, err := projectService.Create(ctx, owner, projectName, "blank")
	if err != nil {
		t.Fatal(err)
	}
	legacyProject, err := projectService.Create(ctx, owner, projectName, "blank")
	if err != nil {
		t.Fatal(err)
	}
	var raw [32]byte
	rand.Read(raw[:])
	invite := base64.RawURLEncoding.EncodeToString(raw[:])
	hash := sha256.Sum256([]byte(invite))
	_, err = db.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_invites(id,project_id,email,role,token_hash,expires_at)
		VALUES ($1,$2,$3,'review',$4,CURRENT_TIMESTAMP + INTERVAL '1 day')`, owner, project.ID, users[recipient].Email, hash[:])
	if err != nil {
		t.Fatal(err)
	}
	user := func(r *http.Request) (User, bool) {
		cookie, err := r.Cookie("local-invite-user")
		if err != nil {
			return User{}, false
		}
		value, ok := users[cookie.Value]
		return value, ok
	}
	const csrfToken = "invite-browser-test-csrf"
	csrf := func(r *http.Request) string {
		if _, ok := user(r); ok {
			return csrfToken
		}
		return ""
	}
	site, err := New(frontendArtifacts(frontend), user, csrf)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	site.Register(mux)
	if err := site.RegisterInvitations(mux, projectService); err != nil {
		t.Fatal(err)
	}
	projectService.Register(mux, func(r *http.Request) (string, bool) {
		current, ok := user(r)
		return current.ID, ok
	})
	mux.HandleFunc("GET /login", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("Sign in")) })
	mux.HandleFunc("GET /project/{projectID}", func(w http.ResponseWriter, r *http.Request) {
		current, ok := user(r)
		if _, err := projectService.OpenProject(r.Context(), current.ID, r.PathValue("projectID")); !ok || err != nil {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("Project opened"))
	})
	handler := httpapp.ProtectSessionWrites(csrf, mux)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	base := "/project/" + project.ID
	ownerRequest := func(method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("X-CSRF-Token", csrfToken)
		request.AddCookie(&http.Cookie{Name: "local-invite-user", Value: owner})
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != status {
			t.Fatalf("could not configure sharing, status=%d", response.Code)
		}
		return response
	}
	response := ownerRequest("POST", base+"/sharing-link", `{"privileges":"readOnly"}`, http.StatusOK)
	var link struct{ Token string }
	if err := json.Unmarshal(response.Body.Bytes(), &link); err != nil || link.Token == "" {
		t.Fatalf("could not enable sharing, status=%d, decoding error=%v", response.Code, err)
	}
	legacyBase := "/project/" + legacyProject.ID
	ownerRequest("POST", legacyBase+"/settings/admin", `{"publicAccessLevel":"tokenBased"}`, http.StatusNoContent)
	response = ownerRequest("GET", legacyBase+"/tokens", "", http.StatusOK)
	var original struct{ ReadOnly, ReadAndWrite string }
	if err := json.Unmarshal(response.Body.Bytes(), &original); err != nil || original.ReadOnly == "" || original.ReadAndWrite == "" {
		t.Fatalf("could not load legacy sharing links, decoding error=%v", err)
	}
	fixture, err := json.Marshal(map[string]string{
		"project": project.ID, "legacyProject": legacyProject.ID, "projectName": projectName,
		"recipient": recipient, "viewer": viewer,
		"share": base + "/share#" + link.Token, "privateShare": legacyBase + "/share#" + link.Token,
		"invite":  base + "/invite/token/" + invite,
		"invalid": base + "/invite/token/invalid", "legacyUser": legacyUser,
		"legacyReader": "/read/" + original.ReadOnly, "legacyEditor": "/" + original.ReadAndWrite,
	})
	if err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(ctx, "node", filepath.Join(frontend, "test-sharing.cjs"),
		filepath.Join(rootDir, "prototypes", "collaboration", "node_modules", "playwright-core"), chrome, srv.URL, string(fixture))
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("upstream invite browser test: %v\n%s", err, output)
	}
	for id, role := range map[string]string{recipient: "review", viewer: "readOnly"} {
		view, err := projectService.OpenProject(ctx, id, project.ID)
		if err != nil || view.PrivilegeLevel != role {
			t.Fatalf("browser invitation did not grant %s: %v", role, err)
		}
	}
	if view, err := projectService.OpenProject(ctx, legacyUser, legacyProject.ID); err != nil || view.PrivilegeLevel != "readAndWrite" {
		t.Fatalf("browser legacy link did not grant readAndWrite: %v", err)
	}
}
