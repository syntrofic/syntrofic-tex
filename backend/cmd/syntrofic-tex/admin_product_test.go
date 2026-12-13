package main

import (
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestProductOriginalAdminPages(t *testing.T) {
	dsn, assets := os.Getenv("SYNTROFIC_TEX_ADMIN_PRODUCT_TEST_DATABASE_URL"), os.Getenv("SYNTROFIC_TEX_ADMIN_TEST_FRONTEND_DIR")
	if dsn == "" || assets == "" {
		t.Skip("set the disposable admin database and original frontend artifact")
	}
	ctx := t.Context()
	configureProductTestOIDC(t)
	t.Setenv("SYNTROFIC_TEX_FRONTEND_DIR", assets)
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

	operator := createProductTestUser(t, db, "Site operator")
	owner := createProductTestUser(t, db, "Local project customer")
	defer func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.admin_audit_entries WHERE initiator_id=$1`, operator.id)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, owner.id)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id IN ($1,$2)`, operator.id, owner.id)
	}()
	projectName := "Authorized Admin Inventory Fixture " + owner.id[:6]
	project, err := projects.New(db).Create(ctx, owner.id, projectName, "blank")
	if err != nil {
		t.Fatal(err)
	}
	var deletedDocumentBytes [12]byte
	rand.Read(deletedDocumentBytes[:])
	deletedDocument := hex.EncodeToString(deletedDocumentBytes[:])
	if _, err := db.ExecContext(ctx, `WITH fixture AS (
		INSERT INTO syntrofic_tex.project_entries(project_id,id,parent_id,kind,name,body)
		SELECT $1,$2,id,'doc','Deleted browser chapter.tex','Historical browser test document'
		  FROM syntrofic_tex.project_entries WHERE project_id=$1 AND parent_id IS NULL
	) UPDATE syntrofic_tex.projects SET revision=revision+1 WHERE id=$1`, project.ID, deletedDocument); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `WITH fixture AS (
		DELETE FROM syntrofic_tex.project_entries WHERE project_id=$1 AND id=$2
	) UPDATE syntrofic_tex.projects SET revision=revision+1 WHERE id=$1`, project.ID, deletedDocument); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SYNTROFIC_TEX_ADMIN_USER_IDS", operator.id)
	t.Setenv("SYNTROFIC_TEX_ENABLE_TEMPLATES", "true")
	handler, err := newProduct(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProduct(handler)
	get := func(user productTestUser, path string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		if user.session != "" {
			request.AddCookie(&http.Cookie{Name: "syntrofic_tex_session", Value: user.session})
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	if result := get(productTestUser{}, "/admin/user"); result.Code != http.StatusSeeOther {
		t.Fatalf("anonymous admin page returned %d", result.Code)
	}
	for path, marker := range map[string]string{
		"/admin/user":                  "ol-adminUsersInitialResult",
		"/admin/user/" + owner.id:      "ol-adminUser",
		"/admin/project":               "ol-adminUsersOptions",
		"/admin/project/" + project.ID: projectName,
	} {
		denied := get(owner, path)
		if denied.Code != http.StatusForbidden || strings.Contains(denied.Body.String(), marker) {
			t.Fatalf("ordinary user received admin page %s with status %d", path, denied.Code)
		}
		allowed := get(operator, path)
		if allowed.Code != http.StatusOK || !strings.Contains(allowed.Body.String(), marker) {
			t.Fatalf("operator did not receive original admin page %s, status %d", path, allowed.Code)
		}
	}
	adminNavigation := get(operator, "/project")
	userNavigation := get(owner, "/project")
	if adminNavigation.Code != http.StatusOK || userNavigation.Code != http.StatusOK ||
		!strings.Contains(adminNavigation.Body.String(), `&quot;canDisplayAdminMenu&quot;:true`) ||
		strings.Contains(userNavigation.Body.String(), `&quot;canDisplayAdminMenu&quot;:true`) {
		t.Fatal("the admin navigation was not limited to the configured operator")
	}

	adminProjects := get(operator, "/admin/projects/list")
	if adminProjects.Code != http.StatusOK || !strings.Contains(adminProjects.Body.String(), projectName) {
		t.Fatalf("original admin project API did not list its record: %d %s", adminProjects.Code, adminProjects.Body.String())
	}
	if list := get(operator, "/admin/templates/list"); list.Code != http.StatusOK {
		t.Fatalf("configured gallery did not enable the original admin template route: %d", list.Code)
	}
	if result := get(owner, "/admin/users/list"); result.Code != http.StatusForbidden {
		t.Fatalf("ordinary account reached the admin JSON listing: %d", result.Code)
	}
	if chrome := os.Getenv("SYNTROFIC_TEX_CHROME"); chrome != "" {
		server := httptest.NewServer(handler)
		defer server.Close()
		repo, err := filepath.Abs("../../..")
		if err != nil {
			t.Fatal(err)
		}
		browser := exec.CommandContext(ctx, "node", filepath.Join(repo, "backend", "frontend", "test-admin.cjs"),
			filepath.Join(repo, "prototypes", "collaboration", "node_modules", "playwright-core"),
			chrome, server.URL, owner.id, project.ID, projectName, deletedDocument)
		browser.Env = append(os.Environ(), "SYNTROFIC_TEX_ADMIN_TEST_SESSION="+operator.session,
			"SYNTROFIC_TEX_ADMIN_TEST_OWNER_SESSION="+owner.session)
		if output, err := browser.CombinedOutput(); err != nil {
			t.Fatalf("original admin browser failed: %v\n%s", err, output)
		}
		if result := get(operator, "/admin/project/"+project.ID); result.Code != http.StatusNotFound {
			t.Fatalf("project page survived the browser purge: %d", result.Code)
		}
		if result := get(operator, "/admin/user/"+operator.id+"/audit-log/list?operation=purge-deleted-project"); result.Code != http.StatusOK || !strings.Contains(result.Body.String(), project.ID) {
			t.Fatalf("browser permanent purge was not audited: %d", result.Code)
		}
	}
}
