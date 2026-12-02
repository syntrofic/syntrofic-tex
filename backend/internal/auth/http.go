package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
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

func CurrentUser(ctx context.Context) (User, bool) {
	data, ok := ctx.Value(sessionContextKey{}).(sessionData)
	return data.user, ok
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
	token, err := s.createSession(r.Context(), account, s.readCookie(r, sessionCookie))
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
	target = safeRedirect(target, "/login")
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"redir": target})
		return
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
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
