package webpages

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/learn"
	"github.com/syntrofic/syntrofic-tex/backend/internal/preferences"
)

func TestPreferencesGitBridgeAccessLearnAndMaintenancePages(t *testing.T) {
	artifacts := fstest.MapFS{
		"settings.gohtml":     {Data: []byte(`<meta name="ol-gitBridgeEnabled" {{ if .GitBridgeEnabled }}content=""{{ end }}><span>{{ .DropboxFlash.Key }}</span>`)},
		"learn.gohtml":        {Data: []byte(`<h1>{{ .Article.Title }}</h1><div>{{ .Article.Body }}</div>`)},
		"learn-guest.gohtml":  {Data: []byte(`<main>{{ .Article.Title }}</main>`)},
		"closed.gohtml":       {Data: []byte(`<p>Member maintenance {{ .User.ID }}</p>`)},
		"closed-guest.gohtml": {Data: []byte(`<p>Guest maintenance</p>`)},
	}
	service := &Service{
		artifacts: artifacts,
		csrf:      func(*http.Request) string { return "csrf-tok" },
		user: func(r *http.Request) (User, bool) {
			id := r.Header.Get("X-User")
			return User{ID: id, Email: id + "@example.test"}, id != ""
		},
	}
	service.Configure(Options{
		GitBridgeEnabled: true,
		GitBridgeAccess: func(_ context.Context, user string) (bool, error) {
			if user == "err-user" {
				return false, errors.New("db down")
			}
			return user == "git-user", nil
		},
		DropboxFlash: func(_ context.Context, _ string) (DropboxFlash, error) {
			return DropboxFlash{Key: "linked_ok", Success: true}, nil
		},
	})

	mux := http.NewServeMux()
	if err := service.RegisterPreferences(mux, func(context.Context, string) (preferences.State, error) {
		return preferences.Default(), nil
	}); err != nil {
		t.Fatal(err)
	}

	wiki, err := learn.New(learn.Config{
		BaseURL:  "https://wiki.example.org",
		CacheDir: t.TempDir(),
		Fetch: func(_ context.Context, endpoint string, _ int64) ([]byte, error) {
			u, _ := url.Parse(endpoint)
			page := u.Query().Get("page")
			if page == "Missing" {
				return []byte(`{"error":{"code":"missingtitle"}}`), nil
			}
			if page == "Broken" {
				return nil, errors.New("offline")
			}
			return json.Marshal(map[string]any{"parse": map[string]any{"title": page, "text": map[string]string{"*": "<p>Body</p>"}}})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.RegisterLearn(mux, wiki); err != nil {
		t.Fatal(err)
	}

	maint, err := service.MaintenancePage()
	if err != nil {
		t.Fatal(err)
	}

	reqGit := httptest.NewRequest(http.MethodGet, "/user/settings?oauth-complete=dropbox", nil)
	reqGit.Header.Set("X-User", "git-user")
	resGit := httptest.NewRecorder()
	mux.ServeHTTP(resGit, reqGit)
	if resGit.Code != http.StatusOK || !strings.Contains(resGit.Body.String(), `content=""`) || !strings.Contains(resGit.Body.String(), "linked_ok") {
		t.Fatalf("git-user settings unexpected: %d %s", resGit.Code, resGit.Body.String())
	}

	reqNoGit := httptest.NewRequest(http.MethodGet, "/user/settings", nil)
	reqNoGit.Header.Set("X-User", "plain-user")
	resNoGit := httptest.NewRecorder()
	mux.ServeHTTP(resNoGit, reqNoGit)
	if resNoGit.Code != http.StatusOK || strings.Contains(resNoGit.Body.String(), `content=""`) {
		t.Fatalf("plain-user settings unexpectedly enabled gitBridge: %d %s", resNoGit.Code, resNoGit.Body.String())
	}

	reqErr := httptest.NewRequest(http.MethodGet, "/user/settings", nil)
	reqErr.Header.Set("X-User", "err-user")
	resErr := httptest.NewRecorder()
	mux.ServeHTTP(resErr, reqErr)
	if resErr.Code != http.StatusServiceUnavailable {
		t.Fatalf("err-user settings status = %d, want 503", resErr.Code)
	}

	resLearn := httptest.NewRecorder()
	mux.ServeHTTP(resLearn, httptest.NewRequest(http.MethodGet, "/learn", nil))
	if resLearn.Code != http.StatusOK || !strings.Contains(resLearn.Header().Get("Content-Security-Policy"), "https://wiki.example.org") {
		t.Fatalf("guest /learn unexpected: %d csp=%q", resLearn.Code, resLearn.Header().Get("Content-Security-Policy"))
	}

	resMissing := httptest.NewRecorder()
	mux.ServeHTTP(resMissing, httptest.NewRequest(http.MethodGet, "/learn/latex/Missing", nil))
	if resMissing.Code != http.StatusNotFound {
		t.Fatalf("/learn/latex/Missing = %d, want 404", resMissing.Code)
	}

	resBroken := httptest.NewRecorder()
	mux.ServeHTTP(resBroken, httptest.NewRequest(http.MethodGet, "/learn/latex/Broken", nil))
	if resBroken.Code != http.StatusServiceUnavailable {
		t.Fatalf("/learn/latex/Broken = %d, want 503", resBroken.Code)
	}

	resMaintRoot := httptest.NewRecorder()
	maint.ServeHTTP(resMaintRoot, httptest.NewRequest(http.MethodGet, "/", nil))
	if resMaintRoot.Code != http.StatusOK || !strings.Contains(resMaintRoot.Body.String(), "Guest maintenance") {
		t.Fatalf("guest maintenance root = %d %s", resMaintRoot.Code, resMaintRoot.Body.String())
	}

	reqMaintMember := httptest.NewRequest(http.MethodGet, "/project", nil)
	reqMaintMember.Header.Set("X-User", "git-user")
	resMaintMember := httptest.NewRecorder()
	maint.ServeHTTP(resMaintMember, reqMaintMember)
	if resMaintMember.Code != http.StatusServiceUnavailable || !strings.Contains(resMaintMember.Body.String(), "git-user") {
		t.Fatalf("member maintenance /project = %d %s", resMaintMember.Code, resMaintMember.Body.String())
	}

	for day, wantSuffix := range map[int]string{1: "1st", 2: "2nd", 3: "3rd", 4: "4th", 11: "11th", 12: "12th", 13: "13th", 21: "21st", 22: "22nd", 23: "23rd"} {
		formatted := formatSessionTime(time.Date(2026, time.May, day, 15, 4, 0, 0, time.UTC))
		if !strings.HasPrefix(formatted, wantSuffix+" ") {
			t.Fatalf("day %d formatted as %q, want prefix %q", day, formatted, wantSuffix)
		}
	}
}
