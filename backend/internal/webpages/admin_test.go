package webpages

import (
	"context"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"testing/fstest"
)

func TestOriginalAdminPagesHideBootstrapFromOrdinaryAccounts(t *testing.T) {
	var artifacts fs.FS = fstest.MapFS{
		"admin-site.gohtml":     {Data: []byte(`{{ range .AdminDetail }}{{ .Content }}{{ end }}`)},
		"admin-users.gohtml":    {Data: []byte(`<meta name="ol-adminUsersInitialResult" content="{{ json .AdminResult }}">`)},
		"admin-user.gohtml":     {Data: []byte(`<meta name="ol-adminUser" content="{{ json .AdminDetail }}">`)},
		"admin-projects.gohtml": {Data: []byte(`<meta name="ol-adminUsersOptions" content="{{ json .AdminOptions }}">`)},
		"admin-project.gohtml":  {Data: []byte(`<meta name="ol-adminProject" content="{{ json .AdminDetail }}">`)},
	}
	if directory := os.Getenv("SYNTROFIC_TEX_ADMIN_TEST_FRONTEND_DIR"); directory != "" {
		artifacts = os.DirFS(directory)
	}
	service := &Service{
		artifacts: artifacts,
		csrf:      func(*http.Request) string { return "csrf-fixture" },
		user: func(r *http.Request) (User, bool) {
			id := r.Header.Get("X-Test-User")
			return User{ID: id}, id != ""
		},
	}
	mux := http.NewServeMux()
	calls := 0
	if err := service.RegisterAdminPages(mux, func(user string) bool { return user == "admin" },
		func(_ context.Context, kind, id string, query url.Values) (AdminView, error) {
			calls++
			if id == "missing" {
				return AdminView{}, fs.ErrNotExist
			}
			if kind == "admin-site" {
				return AdminView{Detail: []struct{ Content string }{{"Status bulletin"}}}, nil
			}
			return AdminView{Result: []string{query.Get("q")}, Detail: id, Options: kind}, nil
		}); err != nil {
		t.Fatal(err)
	}
	send := func(user, route string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, route, nil)
		request.Header.Set("X-Test-User", user)
		reply := httptest.NewRecorder()
		mux.ServeHTTP(reply, request)
		return reply
	}
	if absent := send("", "/admin/user"); absent.Code != http.StatusSeeOther {
		t.Fatalf("anonymous admin page returned %d", absent.Code)
	}
	if blocked := send("reader", "/admin/user"); blocked.Code != http.StatusForbidden || calls != 0 {
		t.Fatalf("ordinary account received an admin bootstrap: %d, %d loads", blocked.Code, calls)
	}
	for route, want := range map[string]string{
		"/admin":              "Status bulletin",
		"/admin/user?q=Local": "Local", "/admin/user/visible": "visible", "/admin/project": "admin-projects",
		"/admin/project/sample": "sample",
	} {
		page := send("admin", route)
		if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), want) {
			t.Fatalf("%s returned %d %s", route, page.Code, page.Body.String())
		}
	}
	if absent := send("admin", "/admin/project/missing"); absent.Code != http.StatusNotFound {
		t.Fatalf("unknown admin project returned %d", absent.Code)
	}
}
