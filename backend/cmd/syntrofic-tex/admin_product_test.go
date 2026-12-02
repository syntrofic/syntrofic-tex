package main

import (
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
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, owner.id)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id IN ($1,$2)`, operator.id, owner.id)
	}()
	const projectName = "Authorized Admin Inventory Fixture"
	project, err := projects.New(db).Create(ctx, owner.id, projectName, "blank")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SYNTROFIC_TEX_ADMIN_USER_IDS", operator.id)
	t.Setenv("SYNTROFIC_TEX_ENABLE_TEMPLATES", "true")
	handler, err := newProduct(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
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
			chrome, server.URL, owner.id, project.ID, projectName)
		browser.Env = append(os.Environ(), "SYNTROFIC_TEX_ADMIN_TEST_SESSION="+operator.session)
		if output, err := browser.CombinedOutput(); err != nil {
			t.Fatalf("original admin browser failed: %v\n%s", err, output)
		}
	}
}
