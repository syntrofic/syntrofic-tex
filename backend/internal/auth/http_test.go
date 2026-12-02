package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSafeRedirect(t *testing.T) {
	for _, path := range []string{"/project", "/project/1?tab=files#document"} {
		if got := safeRedirect(path, "/project"); got != path {
			t.Errorf("safeRedirect(%q) = %q", path, got)
		}
	}
	for _, path := range []string{
		"", "project", "https://elsewhere.example", "//elsewhere.example", "/\\elsewhere.example",
		"/%2felsewhere.example", "/%5celsewhere.example", "/project%0a", "/\t/elsewhere.example",
	} {
		if got := safeRedirect(path, "/project"); got != "/project" {
			t.Errorf("safeRedirect(%q) = %q", path, got)
		}
	}
}

func TestSecureSessionCookie(t *testing.T) {
	s := &Service{secure: true}
	w := httptest.NewRecorder()
	s.writeCookie(w, sessionCookie, newToken(), sessionLifetime)
	cookies := w.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("got %d cookies, want one", len(cookies))
	}
	cookie := cookies[0]
	if !strings.HasPrefix(cookie.Name, "__Host-") || cookie.Path != "/" || cookie.Domain != "" ||
		!cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("wrong cookie attributes")
	}
}
