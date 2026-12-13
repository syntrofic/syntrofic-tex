package webpages

import (
	"context"
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

const testShell = `<html><head><meta name="ol-csrfToken" content="{{ .CSRFToken }}"><meta name="ol-user" data-type="json" content="{{ json .User }}"></head><body><div id="project-list-root"></div><script nonce="{{ .ScriptNonce }}" src="/js/project-list.js"></script></body></html>`

func testService(t *testing.T, user func(*http.Request) (User, bool)) http.Handler {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "public", "js"), 0750); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"project-list.gohtml":       testShell,
		"public/manifest.json":      "{}",
		"public/js/project-list.js": "console.log('test')",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	service, err := New(dir, user, func(*http.Request) string { return "test-csrf-token" })
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	service.Register(mux)
	return mux
}

func TestProjectListEncodesUserInMetaAttribute(t *testing.T) {
	user := User{ID: "test-id", Email: "test@example.com", FirstName: `Anne "Kate" & 王`}
	handler := testService(t, func(*http.Request) (User, bool) { return user, true })
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/project", nil))
	if res.Code != http.StatusOK {
		t.Fatalf("got status %d, body %s", res.Code, res.Body.String())
	}
	if got := res.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Errorf("got cache policy %q", got)
	}
	matches := regexp.MustCompile(`name="ol-user" data-type="json" content="([^"]*)"`).FindStringSubmatch(res.Body.String())
	if len(matches) != 2 {
		t.Fatalf("missing user metadata in %s", res.Body.String())
	}
	var got User
	if err := json.Unmarshal([]byte(html.UnescapeString(matches[1])), &got); err != nil {
		t.Fatal(err)
	}
	if got != user || !strings.Contains(res.Body.String(), "test-csrf-token") {
		t.Errorf("got user %+v and HTML body %s", got, res.Body.String())
	}
	nonce := regexp.MustCompile(`nonce="([^"]+)"`).FindStringSubmatch(res.Body.String())
	if len(nonce) != 2 || !strings.Contains(res.Header().Get("Content-Security-Policy"), "'nonce-"+html.UnescapeString(nonce[1])+"'") {
		t.Error("script and CSP nonces differ")
	}
}

func TestProjectListRedirectAndPublicAssets(t *testing.T) {
	handler := testService(t, func(*http.Request) (User, bool) { return User{}, false })
	for _, tc := range []struct {
		request string
		want    int
	}{
		{"/project", http.StatusSeeOther},
		{"/js/project-list.js", http.StatusOK},
		{"/js/missing.js", http.StatusNotFound},
		{"/js/", http.StatusNotFound},
		{"/project-list.gohtml", http.StatusNotFound},
	} {
		t.Run(tc.request, func(t *testing.T) {
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, tc.request, nil))
			if res.Code != tc.want {
				t.Fatalf("got %d, want %d", res.Code, tc.want)
			}
			if tc.request == "/project" && res.Header().Get("Location") != "/login?redir=%2Fproject" {
				t.Errorf("got redirect %q", res.Header().Get("Location"))
			}
		})
	}
}

func TestRootRedirectsBySessionState(t *testing.T) {
	signedOut := testService(t, func(*http.Request) (User, bool) { return User{}, false })
	resOut := httptest.NewRecorder()
	signedOut.ServeHTTP(resOut, httptest.NewRequest(http.MethodGet, "/", nil))
	if resOut.Code != http.StatusFound || resOut.Header().Get("Location") != "/login" {
		t.Fatalf("signed-out GET /: code=%d loc=%q", resOut.Code, resOut.Header().Get("Location"))
	}

	signedIn := testService(t, func(*http.Request) (User, bool) { return User{ID: "u1"}, true })
	resIn := httptest.NewRecorder()
	signedIn.ServeHTTP(resIn, httptest.NewRequest(http.MethodGet, "/", nil))
	if resIn.Code != http.StatusFound || resIn.Header().Get("Location") != "/project" {
		t.Fatalf("signed-in GET /: code=%d loc=%q", resIn.Code, resIn.Header().Get("Location"))
	}
}

func TestEditorDetachRoutesAndTagDashboardCoexist(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "public", "socket.io"), 0750); err != nil {
		t.Fatal(err)
	}
	const editorShell = `<html><head><meta name="ol-detachRole" data-type="string" {{ if .DetachRole }}content="{{ .DetachRole }}"{{ end }}></head><body>{{ .Project.ID }}</body></html>`
	for name, data := range map[string]string{
		"project-list.gohtml":            testShell,
		"editor.gohtml":                  editorShell,
		"editor-guest.gohtml":            editorShell,
		"public/manifest.json":           "{}",
		"public/socket.io/socket.io.js":  "// socket",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	service, err := New(dir, func(*http.Request) (User, bool) { return User{ID: "u1"}, true }, func(*http.Request) string { return "csrf" })
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	service.Register(mux)
	err = service.RegisterEditor(mux, func(_ context.Context, _, projectID string) (projects.ProjectView, error) {
		return projects.ProjectView{ID: projectID}, nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		path     string
		wantRole string
	}{
		{"/project/0123456789abcdef01234567", ""},
		{"/project/0123456789abcdef01234567/detacher", `content="detacher"`},
		{"/project/0123456789abcdef01234567/detached", `content="detached"`},
	} {
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if res.Code != http.StatusOK {
			t.Fatalf("%s: status %d", tc.path, res.Code)
		}
		if tc.wantRole == "" && strings.Contains(res.Body.String(), "content=") {
			t.Fatalf("%s: unexpected content attribute in %s", tc.path, res.Body.String())
		}
		if tc.wantRole != "" && !strings.Contains(res.Body.String(), tc.wantRole) {
			t.Fatalf("%s: missing %s in %s", tc.path, tc.wantRole, res.Body.String())
		}
	}

	tagRes := httptest.NewRecorder()
	mux.ServeHTTP(tagRes, httptest.NewRequest(http.MethodGet, "/project/tags/0123456789abcdef01234567", nil))
	if tagRes.Code != http.StatusOK || !strings.Contains(tagRes.Body.String(), "project-list-root") {
		t.Fatalf("tag dashboard broken: code=%d body=%s", tagRes.Code, tagRes.Body.String())
	}
}
