package admin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/history"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/templates"
	"github.com/syntrofic/syntrofic-tex/backend/internal/workbench"
)

func TestAdminUsesCasdoorSessionAndAuditsActions(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_TEST_ADMIN_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_ADMIN_DATABASE_URL or SYNTROFIC_TEX_TEST_DATABASE_URL to a disposable PostgreSQL database")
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
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/openid-configuration" {
			t.Errorf("attempted account request to %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		issuer := "http://" + r.Host
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": issuer,
			"authorization_endpoint": issuer + "/authorize", "token_endpoint": issuer + "/token", "jwks_uri": issuer + "/jwks"})
	}))
	defer fixture.Close()
	login, err := auth.New(ctx, db, auth.Config{Issuer: fixture.URL, ClientID: "fixture", ClientSecret: "local", RedirectURL: "http://127.0.0.1:8080/auth/callback"})
	if err != nil {
		t.Fatal(err)
	}
	actorID, targetID, guestID := fixtureID(), fixtureID(), fixtureID()
	for _, item := range []struct{ id, issuer, email string }{
		{actorID, fixture.URL, "admin-" + actorID + "@example.test"},
		{targetID, fixture.URL, "user-" + targetID + "@example.test"},
		{guestID, guestIssuer, "guest-" + guestID + "@example.test"},
	} {
		if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users
			(id,issuer,subject,email,email_verified,first_name,login_count,last_logged_in)
			VALUES ($1,$2,$1,$3,true,'Admin fixture',2,CURRENT_TIMESTAMP)`, item.id, item.issuer, item.email); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.admin_audit_entries WHERE initiator_id=$1`, actorID)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.templates WHERE owner_id=$1`, targetID)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, targetID)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id=ANY($1)`, []string{actorID, targetID, guestID})
	}()

	actor := createTestSession(t, db, actorID)
	oldActor := createTestSession(t, db, actorID)
	target := createTestSession(t, db, targetID)
	otherTarget := createTestSession(t, db, targetID)
	store := projects.New(db)
	project, err := store.Create(ctx, targetID, "Admin fixture "+targetID, "none")
	if err != nil {
		t.Fatal(err)
	}
	deletedDoc := fixtureID()
	const deletedDocBody = "retained source 文档"
	if _, err := db.ExecContext(ctx, `WITH new_doc AS (
		INSERT INTO syntrofic_tex.project_entries (project_id,id,parent_id,kind,name,body)
		SELECT $1,$2,id,'doc','Deleted chapter.tex',$3 FROM syntrofic_tex.project_entries
		 WHERE project_id=$1 AND parent_id IS NULL
	)
	UPDATE syntrofic_tex.projects SET revision=revision+1 WHERE id=$1`, project.ID, deletedDoc, deletedDocBody); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `WITH delete_doc AS (
		DELETE FROM syntrofic_tex.project_entries WHERE project_id=$1 AND id=$2
	)
	UPDATE syntrofic_tex.projects SET revision=revision+1 WHERE id=$1`, project.ID, deletedDoc); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE syntrofic_tex.project_members SET trashed=true WHERE project_id=$1 AND user_id=$2`, project.ID, targetID); err != nil {
		t.Fatal(err)
	}
	gateway, err := workbench.New(db, workbench.Config{Enabled: true, TokenQuota: 100, TokenQuotaPeriod: "week"})
	if err != nil {
		t.Fatal(err)
	}
	period, start, _ := gateway.CurrentQuotaWindow(time.Now())
	for _, from := range []time.Time{start, start.AddDate(0, 0, -7)} {
		if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.user_ai_usage(user_id,period,starts_on,tokens)
			VALUES ($1,$2,$3,70)`, targetID, period, from.Format(time.DateOnly)); err != nil {
			t.Fatal(err)
		}
	}
	gallery, err := templates.New(db, store,
		func(context.Context, string, string, string) (projects.Snapshot, []byte, error) {
			return projects.Snapshot{}, nil, projects.ErrNotFound
		}, func(context.Context, string, string, string) ([]byte, []byte, error) {
			return nil, nil, projects.ErrNotFound
		}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	templateID := fixtureID()
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.templates
		(id,owner_id,source_project_id,name,category,language,license,author_markdown,description_markdown,
		compiler,image_name,main_file,source_snapshot,pdf,preview_object_id,thumbnail_object_id)
		VALUES ($1,$2,$3,$4,'misc','en','MIT','An [Author](https://example.test)','Local description',
		'pdflatex','','main.tex','\x'::bytea,'\x'::bytea,'00000000-0000-0000-0000-000000000001','00000000-0000-0000-0000-000000000002')`,
		templateID, targetID, project.ID, "Admin template "+templateID); err != nil {
		t.Fatal(err)
	}
	var events []string
	projectHistory := history.New(db, store, func(_ context.Context, id, name string, _ ...any) {
		if id == project.ID {
			events = append(events, name)
		}
	})
	service, err := New(db, Config{IDs: actorID + "," + actorID, Workbench: gateway, Projects: store, Gallery: gallery, History: projectHistory})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	service.Register(mux)
	mux.HandleFunc("GET /session", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := auth.CurrentUser(r.Context()); !ok {
			w.WriteHeader(http.StatusUnauthorized)
		}
	})
	mux.HandleFunc("GET /user-details/{id}", func(w http.ResponseWriter, r *http.Request) {
		data, err := service.UserPage(r.Context(), r.PathValue("id"))
		if err != nil {
			writeAdminError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, data)
	})
	mux.HandleFunc("GET /project-details/{id}", func(w http.ResponseWriter, r *http.Request) {
		data, err := service.ProjectPage(r.Context(), r.PathValue("id"))
		if err != nil {
			writeAdminError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, data)
	})
	handler := login.Middleware(mux)
	call := func(session, method, path, csrf, body string, status int, dest any) {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if session != "" {
			r.AddCookie(&http.Cookie{Name: "syntrofic_tex_session", Value: session})
		}
		if csrf == "valid" {
			value := sha256.Sum256([]byte("syntrofic-tex:csrf:" + session))
			csrf = hex.EncodeToString(value[:])
		}
		r.Header.Set("X-CSRF-Token", csrf)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s returned %d, want %d (%s)", method, path, w.Code, status, w.Body.String())
		}
		if dest != nil {
			if err := json.Unmarshal(w.Body.Bytes(), dest); err != nil {
				t.Fatalf("%s: %v (body %q)", path, err, w.Body.String())
			}
		}
		if strings.HasPrefix(path, "/admin") && w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s made sensitive admin data cacheable", path)
		}
	}

	userPath := "/admin/user/" + targetID
	actorPath := "/admin/user/" + actorID
	projectPath := "/admin/project/" + project.ID
	call("", http.MethodGet, "/admin/users/list", "", "", 401, nil)
	call(target, http.MethodGet, "/admin/users/list", "", "", 403, nil)
	call(target, http.MethodGet, "/user-details/"+actorID, "", "", 403, nil)
	call(actor, http.MethodGet, "/user-details/"+guestID, "", "", 404, nil)

	var users UsersResult
	call(actor, http.MethodGet, "/admin/users/list?search="+targetID+"&page=800&auth="+url.QueryEscape("oidc:"+fixture.URL), "", "", 200, &users)
	if users.Total != 1 || users.Page != 1 || len(users.Users) != 1 || users.Users[0].ID != targetID ||
		users.Counts.Role["user"] != 1 || users.Counts.Auth["oidc:"+fixture.URL] != 1 {
		t.Fatalf("filtered inventory = %+v", users)
	}
	call(actor, http.MethodGet, "/admin/users/list?search="+guestID, "", "", 200, &users)
	if users.Total != 0 || len(users.Users) != 0 {
		t.Fatalf("guest appeared in account inventory: %+v", users.Users)
	}
	var details UserDetailsPage
	call(actor, http.MethodGet, "/user-details/"+targetID, "", "", 200, &details)
	if !details.CasdoorManaged || !details.User.AIEnabled || !details.User.Locked["details"] ||
		len(details.Sessions) != 2 || details.User.Identifiers[0].ExternalUserID != targetID {
		t.Fatalf("user details = %+v", details)
	}

	var projectsPage ProjectsResult
	call(actor, http.MethodGet, userPath+"/projects/list?status=trashed", "", "", 200, &projectsPage)
	if projectsPage.Total != 1 || projectsPage.Projects[0].Owner != nil || projectsPage.Projects[0].ID != project.ID {
		t.Fatalf("owner's projects = %+v", projectsPage)
	}
	link := url.QueryEscape("https://local.example.test/project/" + project.ID + "?param=a#doc")
	call(actor, http.MethodGet, "/admin/projects/list?search="+link, "", "", 200, &projectsPage)
	if projectsPage.Total != 1 || projectsPage.Projects[0].Owner.ID != targetID {
		t.Fatalf("project search by link = %+v", projectsPage)
	}
	var templatesPage TemplatesResult
	call(target, http.MethodGet, "/admin/templates/list", "", "", 403, nil)
	call(actor, http.MethodGet, "/admin/templates/list?search="+templateID, "", "", 200, &templatesPage)
	if templatesPage.Total != 1 || templatesPage.Templates[0].Author != "An Author" || templatesPage.Templates[0].Owner.ID != targetID {
		t.Fatalf("template inventory = %+v", templatesPage)
	}
	call(actor, http.MethodDelete, "/admin/templates/"+templateID, "valid", "", 200, nil)
	call(actor, http.MethodDelete, "/admin/templates/"+templateID, "valid", "", 404, nil)
	call(actor, http.MethodGet, "/admin/templates/list?search="+templateID, "", "", 200, &templatesPage)
	if templatesPage.Total != 0 {
		t.Fatalf("deleted template remains: %+v", templatesPage)
	}
	var projectDetails ProjectDetailsPage
	call(actor, http.MethodGet, "/project-details/"+project.ID, "", "", 200, &projectDetails)
	if projectDetails.Project.MainDocument != "/main.tex" || len(projectDetails.Project.Entries) == 0 ||
		len(projectDetails.Members) != 1 || projectDetails.Members[0].Privilege != "owner" {
		t.Fatalf("project details = %+v", projectDetails)
	}
	if len(projectDetails.DeletedDocs) != 1 || projectDetails.DeletedDocs[0].ID != deletedDoc || !projectDetails.CanRestoreDocuments {
		t.Fatalf("deleted document inventory = %+v", projectDetails.DeletedDocs)
	}
	call(target, http.MethodPost, projectPath+"/doc/"+deletedDoc+"/restore", "valid", "", 403, nil)
	var copy history.RestoredDocument
	call(actor, http.MethodPost, projectPath+"/doc/"+deletedDoc+"/restore", "valid", "", 200, &copy)
	if copy.ID == deletedDoc || !strings.HasPrefix(copy.Name, "Deleted chapter-") || !strings.HasSuffix(copy.Name, ".tex") {
		t.Fatalf("unexpected restored document = %+v", copy)
	}
	var body string
	if err := db.QueryRowContext(ctx, `SELECT body FROM syntrofic_tex.project_entries WHERE project_id=$1 AND id=$2`, project.ID, copy.ID).Scan(&body); err != nil || body != deletedDocBody {
		t.Fatalf("restored document body = %q, %v", body, err)
	}
	if len(events) != 1 || events[0] != "reciveNewDoc" {
		t.Fatalf("restored document events = %v", events)
	}

	call(actor, http.MethodPost, userPath+"/update", "", "{\"aiFeatures\":{\"enabled\":false}}", 403, nil)
	call(actor, http.MethodPost, userPath+"/update", "valid", "{\"aiFeatures\":{\"enabled\":false},\"email\":\"other@example.test\"}", 400, nil)
	call(actor, http.MethodPost, actorPath+"/update", "valid", "{\"aiFeatures\":{\"enabled\":false}}", 400, nil)
	call(actor, http.MethodPost, actorPath+"/ai-usage/reset", "valid", "", 400, nil)
	call(target, http.MethodPost, userPath+"/update", "valid", `{"features":{"versioning":false}}`, 403, nil)
	call(actor, http.MethodPost, actorPath+"/update", "valid", `{"features":{"trackChanges":false}}`, 400, nil)
	call(actor, http.MethodPost, userPath+"/update", "valid", `{"features":{"compileTimeout":601},"aiFeatures":{"enabled":false}}`, 400, nil)
	call(actor, http.MethodPost, userPath+"/update", "valid", `{"features":{"unknownFeature":false}}`, 400, nil)
	call(actor, http.MethodPost, userPath+"/update", "valid", `{"features":{"collaborators":0}}`, 400, nil)
	unchanged, err := gateway.Access(ctx, targetID)
	if err != nil || !unchanged.Allowed {
		t.Fatal("invalid feature input also modified AI access")
	}
	var settings struct {
		AIFeatures aiSetting
		Features   userFeatures
	}
	call(actor, http.MethodPost, userPath+"/update", "valid", `{"features":{"compileTimeout":96,"versioning":false,"trackChanges":false},"aiFeatures":{"enabled":false}}`, 200, &settings)
	access, err := gateway.Access(ctx, targetID)
	if err != nil || access.Allowed || settings.AIFeatures.Enabled {
		t.Fatalf("gateway access after disable = %+v / %v", access, err)
	}
	if settings.Features.CompileTimeout != 96 || settings.Features.Versioning || settings.Features.TrackChanges {
		t.Fatalf("admin update has incorrect feature values: %+v", settings.Features)
	}
	call(actor, http.MethodGet, "/user-details/"+targetID, "", "", 200, &details)
	if details.User.Features != settings.Features {
		t.Fatal("user reload did not retain per-account overrides")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_members(project_id,user_id,role)
		VALUES ($1,$2,'readAndWrite')`, project.ID, actorID); err != nil {
		t.Fatal(err)
	}
	view, err := store.OpenProject(ctx, actorID, project.ID)
	if err != nil || view.Features.CompileTimeout != 96 || view.Features.Versioning || view.Features.TrackChanges {
		t.Fatalf("editor used the collaborator's features: %+v / %v", view.Features, err)
	}
	snapshot, err := store.SnapshotForCompile(ctx, actorID, project.ID)
	if err != nil || snapshot.CompileTimeoutSeconds != 96 {
		t.Fatalf("compile snapshot has timeout %d / %v", snapshot.CompileTimeoutSeconds, err)
	}
	var usage AIUsage
	call(actor, http.MethodGet, userPath+"/ai-usage", "", "", 200, &usage)
	if usage.Used != 70 || usage.Limit == nil || *usage.Limit != 100 {
		t.Fatalf("usage = %+v", usage)
	}
	call(actor, http.MethodPost, userPath+"/ai-usage/reset", "valid", "", 200, &usage)
	if usage.Used != 0 {
		t.Fatalf("usage after reset = %+v", usage)
	}
	var earlier int
	if err := db.QueryRowContext(ctx, `SELECT tokens FROM syntrofic_tex.user_ai_usage WHERE user_id=$1`, targetID).Scan(&earlier); err != nil || earlier != 70 {
		t.Fatalf("reset affected earlier usage: %d / %v", earlier, err)
	}

	var sessions struct{ Sessions []BrowserSession }
	call(actor, http.MethodPost, userPath+"/clear-sessions", "valid", "", 200, &sessions)
	if len(sessions.Sessions) != 0 || sessions.Sessions == nil {
		t.Fatalf("target sessions remain: %+v", sessions)
	}
	call(target, http.MethodGet, "/session", "", "", 401, nil)
	call(otherTarget, http.MethodGet, "/session", "", "", 401, nil)
	call(actor, http.MethodPost, actorPath+"/clear-sessions", "valid", "", 200, &sessions)
	if len(sessions.Sessions) != 1 {
		t.Fatalf("current administrator session lost: %+v", sessions)
	}
	call(oldActor, http.MethodGet, "/session", "", "", 401, nil)
	call(actor, http.MethodGet, "/session", "", "", 200, nil)

	call(actor, http.MethodDelete, projectPath, "valid", "", 200, nil)
	call(actor, http.MethodGet, "/admin/projects/list?search="+project.ID+"&status=deleted", "", "", 200, &projectsPage)
	if projectsPage.Total != 1 || projectsPage.Projects[0].DeletedAt == nil {
		t.Fatalf("project tombstone missing: %+v", projectsPage)
	}
	if _, err := store.OpenProject(ctx, targetID, project.ID); err == nil {
		t.Fatal("deleted project still accessible")
	}
	call(actor, http.MethodPost, projectPath+"/undelete", "valid", "", 200, nil)
	call(actor, http.MethodGet, "/project-details/"+project.ID, "", "", 200, &projectDetails)
	if projectDetails.Project.Status != "active" {
		t.Fatalf("restoration left project in trash: %+v", projectDetails.Project)
	}
	var audit AuditResult
	call(actor, http.MethodGet, actorPath+"/audit-log/list?operation=delete-template", "", "", 200, &audit)
	if audit.Total != 1 || !strings.Contains(string(audit.Entries[0].Info), templateID) {
		t.Fatalf("template audit = %+v", audit)
	}
	call(actor, http.MethodGet, userPath+"/audit-log/list?search=AI", "", "", 200, &audit)
	if audit.Total != 2 || audit.Entries[0].InitiatorID != actorID || audit.Counts.All != 2 {
		t.Fatalf("user audit = %+v", audit)
	}
	call(actor, http.MethodGet, projectPath+"/audit-log/list", "", "", 200, &audit)
	if audit.Total != 3 || audit.Entries[0].Operation != "project-restored" || audit.Entries[2].Operation != "restore-deleted-doc" {
		t.Fatalf("project audit = %+v", audit)
	}
	call(actor, http.MethodDelete, projectPath+"/purge", "valid", "", 404, nil)
	call(actor, http.MethodDelete, projectPath, "valid", "", 200, nil)
	call(actor, http.MethodDelete, projectPath+"/purge", "", "", 403, nil)
	call(actor, http.MethodDelete, projectPath+"/purge", "valid", "", 200, nil)
	call(actor, http.MethodPost, projectPath+"/undelete", "valid", "", 404, nil)
	call(actor, http.MethodGet, "/project-details/"+project.ID, "", "", 404, nil)
	call(actor, http.MethodGet, projectPath+"/audit-log/list", "", "", 200, &audit)
	if audit.Total != 0 {
		t.Fatalf("project audit retained after purge: %+v", audit)
	}
	call(actor, http.MethodGet, actorPath+"/audit-log/list?operation=purge-deleted-project", "", "", 200, &audit)
	if audit.Total != 1 || !strings.Contains(string(audit.Entries[0].Info), project.ID) {
		t.Fatalf("operator's purge audit = %+v", audit)
	}
}

func fixtureID() string {
	var entropy [12]byte
	rand.Read(entropy[:])
	return hex.EncodeToString(entropy[:])
}

func createTestSession(t *testing.T, db *sql.DB, id string) string {
	t.Helper()
	var entropy [32]byte
	rand.Read(entropy[:])
	token := base64.RawURLEncoding.EncodeToString(entropy[:])
	hash := sha256.Sum256([]byte(token))
	if _, err := db.ExecContext(t.Context(), `INSERT INTO syntrofic_tex.sessions
		(token_hash,user_id,expires_at) VALUES ($1,$2,CURRENT_TIMESTAMP+interval '1 hour')`, hash[:], id); err != nil {
		t.Fatal(err)
	}
	return token
}
