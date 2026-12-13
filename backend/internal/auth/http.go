package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const (
	flowCookie    = "syntrofic_tex_oidc"
	sessionCookie = "syntrofic_tex_session"
	projectList   = "/project"
)

type sessionData struct {
	user User
	csrf string
	hash []byte
}

type sessionContextKey struct{}
type clientIPContextKey struct{}

func CurrentUser(ctx context.Context) (User, bool) {
	data, ok := ctx.Value(sessionContextKey{}).(sessionData)
	return data.user, ok
}

func ClientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	if os.Getenv("SYNTROFIC_TEX_TRUST_PROXY") == "true" {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			first, _, _ := strings.Cut(xff, ",")
			if addr, err := netip.ParseAddr(strings.TrimSpace(first)); err == nil {
				return addr.String()
			}
		}
		if realIP := strings.TrimSpace(r.Header.Get("X-Real-IP")); realIP != "" {
			if addr, err := netip.ParseAddr(realIP); err == nil {
				return addr.String()
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if len(host) > 64 {
		return host[:64]
	}
	return host
}

func ClientIPFromContext(ctx context.Context) string {
	ip, _ := ctx.Value(clientIPContextKey{}).(string)
	return ip
}

func UserID(ctx context.Context) (string, bool) {
	user, ok := CurrentUser(ctx)
	return user.ID, ok
}

func CSRFToken(ctx context.Context) string {
	if data, ok := ctx.Value(sessionContextKey{}).(sessionData); ok {
		return data.csrf
	}
	guest, _ := ctx.Value(projectGuestKey{}).(ProjectGuest)
	return guest.csrf
}

// BrowserSessionHash identifies the authenticated application session in storage.
func BrowserSessionHash(ctx context.Context) []byte {
	data, _ := ctx.Value(sessionContextKey{}).(sessionData)
	return append([]byte(nil), data.hash...)
}

func csrfToken(session string) string {
	hash := sha256.Sum256([]byte("syntrofic-tex:csrf:" + session))
	return hex.EncodeToString(hash[:])
}

func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /login", s.login)
	mux.HandleFunc("GET "+s.callbackPath, s.callback)
	mux.HandleFunc("GET /logout", s.logoutPage)
	mux.HandleFunc("POST /logout", s.logout)
}

// SessionActive checks a long-lived connection against the persisted login
// session instead of trusting the user context captured at upgrade time.
func (s *Service) SessionActive(ctx context.Context, r *http.Request, userID string) bool {
	token := s.readCookie(r, sessionCookie)
	if token == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	user, err := s.sessionUser(ctx, token)
	return err == nil && user.ID == userID
}

func (s *Service) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(context.WithValue(r.Context(), clientIPContextKey{}, ClientIP(r)))
		token := s.readCookie(r, sessionCookie)
		if token == "" {
			next.ServeHTTP(w, r)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		user, err := s.sessionUser(ctx, token)
		cancel()
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			unavailable(w)
			return
		}
		if err == nil {
			data := sessionData{user: user, csrf: csrfToken(token), hash: tokenHash(token)}
			r = r.WithContext(context.WithValue(r.Context(), sessionContextKey{}, data))
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Service) login(w http.ResponseWriter, r *http.Request) {
	setAuthHeaders(w)
	target := safeRedirect(r.URL.Query().Get("redir"), projectList)
	if _, loggedIn := UserID(r.Context()); loggedIn {
		http.Redirect(w, r, target, http.StatusFound)
		return
	}
	flow := loginFlow{Nonce: newToken(), Verifier: oauth2.GenerateVerifier(), ReturnPath: target}
	state, browser := newToken(), newToken()
	if err := s.storeFlow(r.Context(), state, browser, flow); err != nil {
		unavailable(w)
		return
	}
	s.writeCookie(w, flowCookie, browser, loginLifetime)
	authorize := s.oauth.AuthCodeURL(state, oidc.Nonce(flow.Nonce), oauth2.S256ChallengeOption(flow.Verifier))
	http.Redirect(w, r, authorize, http.StatusFound)
}

func (s *Service) callback(w http.ResponseWriter, r *http.Request) {
	setAuthHeaders(w)
	query, err := url.ParseQuery(r.URL.RawQuery)
	states := query["state"]
	browser := s.readCookie(r, flowCookie)
	if err != nil || len(states) != 1 || !validToken(states[0]) || browser == "" {
		http.Error(w, "Invalid or expired login request", http.StatusBadRequest)
		return
	}
	flow, err := s.consumeFlow(r.Context(), states[0], browser)
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "Invalid or expired login request", http.StatusBadRequest)
		return
	}
	if err != nil {
		unavailable(w)
		return
	}
	s.writeCookie(w, flowCookie, "", -1)
	codes := query["code"]
	if query.Has("error") || len(codes) != 1 || codes[0] == "" || len(codes[0]) > 4096 {
		http.Error(w, "Login could not be completed", http.StatusBadRequest)
		return
	}
	account, err := s.exchange(r.Context(), codes[0], flow)
	if err != nil {
		http.Error(w, "Login could not be verified", http.StatusUnauthorized)
		return
	}
	token, err := s.createSession(r.Context(), account, s.readCookie(r, sessionCookie), ClientIP(r))
	if errors.Is(err, ErrSuspended) {
		http.Error(w, "Account suspended", http.StatusForbidden)
		return
	}
	if err != nil {
		unavailable(w)
		return
	}
	s.writeCookie(w, sessionCookie, token, sessionLifetime)
	http.Redirect(w, r, flow.ReturnPath, http.StatusSeeOther)
}

func (s *Service) logout(w http.ResponseWriter, r *http.Request) {
	setAuthHeaders(w)
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	var target string
	var err error
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		var body struct{ Redirect string }
		err = json.NewDecoder(r.Body).Decode(&body)
		target = body.Redirect
	} else {
		err = r.ParseForm()
		target = r.PostForm.Get("redirect")
	}
	if err != nil {
		http.Error(w, "Invalid logout request", http.StatusBadRequest)
		return
	}
	if token := s.readCookie(r, sessionCookie); token != "" {
		provided := r.Header.Get("X-CSRF-Token")
		if provided == "" {
			provided = r.PostForm.Get("_csrf")
		}
		if subtle.ConstantTimeCompare([]byte(provided), []byte(csrfToken(token))) != 1 {
			http.Error(w, "Invalid CSRF token", http.StatusForbidden)
			return
		}
		if err := s.revokeSession(r.Context(), token); err != nil {
			unavailable(w)
			return
		}
	}
	s.writeCookie(w, sessionCookie, "", -1)
	target = s.logoutRedirectURL(target)
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"redir": target})
		return
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (s *Service) logoutRedirectURL(explicit string) string {
	if explicit != "" {
		return safeRedirect(explicit, "/logout")
	}
	if s.endSessionURL != "" {
		u, err := url.Parse(s.endSessionURL)
		if err == nil {
			q := u.Query()
			if s.oauth.ClientID != "" {
				q.Set("client_id", s.oauth.ClientID)
			}
			if redir, err := url.Parse(s.oauth.RedirectURL); err == nil && redir.Scheme != "" && redir.Host != "" {
				q.Set("post_logout_redirect_uri", redir.Scheme+"://"+redir.Host+"/logout")
			}
			u.RawQuery = q.Encode()
			return u.String()
		}
	}
	return "/logout"
}

func (s *Service) logoutPage(w http.ResponseWriter, r *http.Request) {
	setAuthHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
	if _, loggedIn := UserID(r.Context()); loggedIn {
		csrf := html.EscapeString(CSRFToken(r.Context()))
		_, _ = w.Write([]byte(`<!doctype html><html><head><meta charset="utf-8"><title>Sign out</title></head><body><h1>Sign out</h1><form method="post" action="/logout"><input type="hidden" name="_csrf" value="` + csrf + `"><button type="submit">Sign out</button></form></body></html>`))
		return
	}
	_, _ = w.Write([]byte(`<!doctype html><html><head><meta charset="utf-8"><title>Signed out</title></head><body><h1>Signed out</h1><p><a href="/login">Sign in</a></p></body></html>`))
}

func setAuthHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

func unavailable(w http.ResponseWriter) {
	setAuthHeaders(w)
	http.Error(w, "Authentication temporarily unavailable", http.StatusServiceUnavailable)
}

func safeRedirect(raw, fallback string) string {
	if len(raw) > 4096 || !validLocalPath(raw) {
		return fallback
	}
	target, err := url.Parse(raw)
	if err != nil || target.IsAbs() || target.Host != "" || !validLocalPath(target.Path) {
		return fallback
	}
	return target.String()
}

func validLocalPath(path string) bool {
	return strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "//") &&
		!strings.Contains(path, "\\") && strings.IndexFunc(path, unicode.IsControl) == -1
}

func (s *Service) cookieName(name string) string {
	if s.secure {
		return "__Host-" + name
	}
	return name
}

func (s *Service) readCookie(r *http.Request, name string) string {
	cookie, err := r.Cookie(s.cookieName(name))
	if err != nil || !validToken(cookie.Value) {
		return ""
	}
	return cookie.Value
}

func (s *Service) writeCookie(w http.ResponseWriter, name, value string, lifetime time.Duration) {
	cookie := &http.Cookie{
		Name: s.cookieName(name), Value: value, Path: "/", Secure: s.secure,
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
		MaxAge: int(lifetime / time.Second), Expires: time.Now().UTC().Add(lifetime),
	}
	if lifetime < 0 {
		cookie.MaxAge = -1
		cookie.Expires = time.Unix(1, 0).UTC()
	}
	http.SetCookie(w, cookie)
}
