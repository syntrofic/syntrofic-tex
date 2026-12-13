package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"golang.org/x/oauth2"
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

func TestLogoutRedirectsAndConfirmationPage(t *testing.T) {
	t.Run("without end_session_endpoint falls back to /logout", func(t *testing.T) {
		s := &Service{callbackPath: DefaultCallbackPath}
		mux := http.NewServeMux()
		s.Register(mux)

		req := httptest.NewRequest(http.MethodPost, "/logout", nil)
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		if res.Code != http.StatusSeeOther || res.Header().Get("Location") != "/logout" {
			t.Fatalf("got code=%d loc=%q", res.Code, res.Header().Get("Location"))
		}
	})

	t.Run("with end_session_endpoint redirects to OIDC logout", func(t *testing.T) {
		s := &Service{
			callbackPath:  DefaultCallbackPath,
			endSessionURL: "https://sso.example/logout",
			oauth: oauth2.Config{
				ClientID:    "tex-client",
				RedirectURL: "https://tex.example/auth/callback",
			},
		}
		mux := http.NewServeMux()
		s.Register(mux)

		req := httptest.NewRequest(http.MethodPost, "/logout", nil)
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		if res.Code != http.StatusSeeOther {
			t.Fatalf("got code=%d", res.Code)
		}
		loc, err := url.Parse(res.Header().Get("Location"))
		if err != nil {
			t.Fatal(err)
		}
		if loc.Scheme != "https" || loc.Host != "sso.example" || loc.Path != "/logout" ||
			loc.Query().Get("client_id") != "tex-client" ||
			loc.Query().Get("post_logout_redirect_uri") != "https://tex.example/logout" {
			t.Fatalf("unexpected OIDC logout redirect %q", res.Header().Get("Location"))
		}
	})

	t.Run("explicit redirect validation", func(t *testing.T) {
		s := &Service{endSessionURL: "https://sso.example/logout"}
		if got := s.logoutRedirectURL("/templates"); got != "/templates" {
			t.Fatalf("safe explicit redirect = %q", got)
		}
		if got := s.logoutRedirectURL("https://evil.example"); got != "/logout" {
			t.Fatalf("unsafe explicit redirect = %q", got)
		}
	})

	t.Run("GET /logout signed-out and signed-in", func(t *testing.T) {
		s := &Service{callbackPath: DefaultCallbackPath}
		mux := http.NewServeMux()
		s.Register(mux)

		resOut := httptest.NewRecorder()
		mux.ServeHTTP(resOut, httptest.NewRequest(http.MethodGet, "/logout", nil))
		if resOut.Code != http.StatusOK || !strings.Contains(resOut.Body.String(), `href="/login"`) {
			t.Fatalf("signed-out GET /logout: code=%d body=%s", resOut.Code, resOut.Body.String())
		}

		reqIn := httptest.NewRequest(http.MethodGet, "/logout", nil)
		ctx := context.WithValue(reqIn.Context(), sessionContextKey{}, sessionData{
			user: User{ID: "u1"},
			csrf: "csrf-val",
		})
		resIn := httptest.NewRecorder()
		mux.ServeHTTP(resIn, reqIn.WithContext(ctx))
		if resIn.Code != http.StatusOK ||
			!strings.Contains(resIn.Body.String(), `<form method="post" action="/logout">`) ||
			!strings.Contains(resIn.Body.String(), `value="csrf-val"`) {
			t.Fatalf("signed-in GET /logout: code=%d body=%s", resIn.Code, resIn.Body.String())
		}
	})

	t.Run("ClientIP respects SYNTROFIC_TEX_TRUST_PROXY", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/login", nil)
		req.RemoteAddr = "10.1.0.5:4444"
		req.Header.Set("X-Forwarded-For", "198.51.100.42, 10.1.0.5")
		t.Setenv("SYNTROFIC_TEX_TRUST_PROXY", "")
		if got := ClientIP(req); got != "10.1.0.5" {
			t.Fatalf("untrusted ClientIP = %q", got)
		}
		t.Setenv("SYNTROFIC_TEX_TRUST_PROXY", "true")
		if got := ClientIP(req); got != "198.51.100.42" {
			t.Fatalf("trusted ClientIP = %q", got)
		}

		// Attacker-prepended X-Forwarded-For must not spoof the real client IP appended by the reverse proxy.
		spoof := httptest.NewRequest(http.MethodGet, "/login", nil)
		spoof.RemoteAddr = "10.1.0.5:4444"
		spoof.Header.Add("X-Forwarded-For", "1.2.3.4")
		spoof.Header.Add("X-Forwarded-For", "198.51.100.42, 10.1.0.5")
		if got := ClientIP(spoof); got != "198.51.100.42" {
			t.Fatalf("anti-spoof ClientIP = %q, want 198.51.100.42", got)
		}
	})

	t.Run("POST /logout accepts empty JSON body and nosniff JSON response", func(t *testing.T) {
		s := &Service{callbackPath: DefaultCallbackPath}
		mux := http.NewServeMux()
		s.Register(mux)

		req := httptest.NewRequest(http.MethodPost, "/logout", strings.NewReader(""))
		req.Header.Set("Content-Type", "Application/JSON; charset=utf-8")
		req.Header.Set("Accept", "Application/JSON")
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		if res.Code != http.StatusOK || res.Header().Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(res.Body.String(), `"/logout"`) {
			t.Fatalf("empty JSON POST /logout: code=%d headers=%v body=%q", res.Code, res.Header(), res.Body.String())
		}

		trailingReq := httptest.NewRequest(http.MethodPost, "/logout", strings.NewReader(`{"redirect":"/project"}{}`))
		trailingReq.Header.Set("Content-Type", "application/json")
		trailingRes := httptest.NewRecorder()
		mux.ServeHTTP(trailingRes, trailingReq)
		if trailingRes.Code != http.StatusBadRequest {
			t.Fatalf("trailing JSON POST /logout = %d, want 400", trailingRes.Code)
		}
	})

	t.Run("cleanClaim strips NUL and caps rune length", func(t *testing.T) {
		if got := cleanClaim("Ada\x00Lovelace", 5); got != "AdaLo" {
			t.Fatalf("cleanClaim = %q, want AdaLo", got)
		}
	})
}
