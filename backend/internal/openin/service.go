// Package openin implements the original Open in Overleaf project request.
package openin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type Config struct {
	PublicURL string
	Fetch     func(context.Context, string, int64) ([]byte, error)
}

type Service struct {
	db       *sql.DB
	projects *projects.Service
	origin   string
	fetch    func(context.Context, string, int64) ([]byte, error)
	render   func(http.ResponseWriter, *http.Request, int, string, string)
}

func New(db *sql.DB, projects *projects.Service, config Config) (*Service, error) {
	origin := strings.TrimRight(config.PublicURL, "/")
	if origin != "" {
		u, err := url.Parse(origin)
		if err != nil || !validOrigin(u) {
			return nil, errors.New("Open in Overleaf requires a valid public origin")
		}
	}
	return &Service{db: db, projects: projects, origin: origin, fetch: config.Fetch}, nil
}

func clientAddress(r *http.Request) string {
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
		return r.RemoteAddr
	}
	return host
}

func validOrigin(u *url.URL) bool {
	return (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" && u.User == nil &&
		u.Path == "" && u.RawQuery == "" && u.Fragment == "" && !u.ForceQuery
}

func (s *Service) PublicOrigin(r *http.Request) string {
	if s.origin != "" {
		return s.origin
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	u, err := url.Parse(scheme + "://" + r.Host)
	if err != nil || !validOrigin(u) {
		return ""
	}
	return u.String()
}

func (s *Service) SetRenderer(render func(http.ResponseWriter, *http.Request, int, string, string)) {
	s.render = render
}

func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /docs", s.open)
	mux.HandleFunc("POST /docs", s.open)
	mux.HandleFunc("HEAD /docs", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Allow", "GET, POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
	})
}

func (s *Service) open(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	ctx := r.Context()
	user, signedIn := auth.UserID(ctx)
	ok, err := s.limit(ctx, r, user)
	if err != nil {
		s.problem(w, r, http.StatusServiceUnavailable, err, "")
		return
	}
	if !ok {
		s.problem(w, r, http.StatusTooManyRequests, invalid("Too many Open in Overleaf requests, please try again shortly."), "")
		return
	}
	query := r.URL.Query()
	if query.Has("resume") {
		s.resume(w, r, user, query.Get("resume"))
		return
	}
	p, err := parseParams(w, r)
	if err != nil {
		s.problem(w, r, http.StatusUnprocessableEntity, err, "")
		return
	}
	externalPost := r.Method == http.MethodPost && s.externalRequest(r)
	if !signedIn || externalPost {
		resume, err := s.stash(ctx, p, externalPost)
		if err != nil {
			s.problem(w, r, http.StatusServiceUnavailable, err, "")
			return
		}
		target := "/docs?resume=" + resume
		// A POST can be cross-site and legitimately omit its SameSite=Lax
		// cookie. A same-origin GET can recover the existing session first.
		if r.Method == http.MethodPost {
			http.Redirect(w, r, target, http.StatusSeeOther)
			return
		}
		login(w, r, target)
		return
	}
	s.createAndRedirect(w, r, user, p)
}

func (s *Service) externalRequest(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	return r.Header.Get("Sec-Fetch-Site") == "cross-site" || (origin != "" && origin != s.PublicOrigin(r))
}

func login(w http.ResponseWriter, r *http.Request, target string) {
	http.Redirect(w, r, "/login?redir="+url.QueryEscape(target), http.StatusSeeOther)
}

func (s *Service) resume(w http.ResponseWriter, r *http.Request, user, token string) {
	hash, valid := resumeHash(token)
	if !valid {
		s.problem(w, r, http.StatusUnprocessableEntity, errExpired, "")
		return
	}
	if user == "" {
		login(w, r, "/docs?resume="+token)
		return
	}
	confirmed := r.Method == http.MethodPost
	if confirmed && !s.validConfirmation(w, r) {
		s.problem(w, r, http.StatusForbidden, invalid("This confirmation could not be verified."), "")
		return
	}

	var payload []byte
	err := s.db.QueryRowContext(r.Context(), `
		DELETE FROM syntrofic_tex.open_in_resumes
		WHERE token_hash=$1 AND expires_at>CURRENT_TIMESTAMP AND (NOT needs_confirmation OR $2)
		RETURNING request`, hash[:], confirmed).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) && !confirmed {
		var requiresConfirmation bool
		check := s.db.QueryRowContext(r.Context(), `SELECT needs_confirmation FROM syntrofic_tex.open_in_resumes
			WHERE token_hash=$1 AND expires_at>CURRENT_TIMESTAMP`, hash[:]).Scan(&requiresConfirmation)
		if check == nil && requiresConfirmation {
			s.problem(w, r, http.StatusOK, invalid("Create a new project using the files submitted from another site?"), token)
			return
		}
		if check != nil {
			err = check
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		s.problem(w, r, http.StatusUnprocessableEntity, errExpired, "")
		return
	}
	var p params
	if err != nil || json.Unmarshal(payload, &p) != nil {
		s.problem(w, r, http.StatusServiceUnavailable, err, "")
		return
	}
	s.createAndRedirect(w, r, user, p)
}

func (s *Service) validConfirmation(w http.ResponseWriter, r *http.Request) bool {
	expected := auth.CSRFToken(r.Context())
	// The global CSRF exemption only applies to this endpoint's published
	// import forms; the same-origin cross-site confirmation always checks CSRF.
	// Chrome can report a null Origin after a no-referrer navigation. In that
	// case the session-bound form token still proves access to the page.
	origin := r.Header.Get("Origin")
	external := r.Header.Get("Sec-Fetch-Site") == "cross-site" ||
		origin != "" && origin != "null" && origin != s.PublicOrigin(r)
	if external || expected == "" {
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	return r.ParseForm() == nil && len(r.PostForm["_csrf"]) == 1 &&
		subtle.ConstantTimeCompare([]byte(r.PostForm.Get("_csrf")), []byte(expected)) == 1
}

func (s *Service) createAndRedirect(w http.ResponseWriter, r *http.Request, user string, p params) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	project, err := s.create(ctx, user, p)
	if err != nil {
		s.problem(w, r, http.StatusUnprocessableEntity, err, "")
		return
	}
	http.Redirect(w, r, "/project/"+project, http.StatusSeeOther)
}

func (s *Service) problem(w http.ResponseWriter, r *http.Request, status int, err error, confirm string) {
	message := "Sorry, something went wrong loading this project into Overleaf."
	var details badInput
	switch {
	case errors.As(err, &details), errors.Is(err, errExpired):
		message = err.Error()
	case errors.Is(err, projects.ErrUploadTooLarge):
		message = "The archive exceeds the project upload limit"
	}
	if s.render != nil {
		s.render(w, r, status, message, confirm)
		return
	}
	http.Error(w, message, status)
}

func (s *Service) stash(ctx context.Context, p params, confirm bool) (string, error) {
	var random [32]byte
	rand.Read(random[:])
	token := base64.RawURLEncoding.EncodeToString(random[:])
	hash := sha256.Sum256(random[:])
	payload, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO syntrofic_tex.open_in_resumes (token_hash,request,needs_confirmation)
		VALUES ($1,$2,$3)`, hash[:], payload, confirm)
	return token, err
}

func resumeHash(token string) ([32]byte, bool) {
	if len(token) != 43 {
		return [32]byte{}, false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	return sha256.Sum256(raw), err == nil && len(raw) == 32
}

func (s *Service) limit(ctx context.Context, r *http.Request, user string) (bool, error) {
	scope := "account:" + user
	if user == "" {
		scope = "address:" + clientAddress(r)
	}
	key := sha256.Sum256([]byte(scope))
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.open_in_limits (scope) VALUES ($1)
		ON CONFLICT (scope) DO UPDATE
		SET started_at=CASE WHEN open_in_limits.started_at<=CURRENT_TIMESTAMP-interval '1 minute'
			THEN CURRENT_TIMESTAMP ELSE open_in_limits.started_at END,
		    used=CASE WHEN open_in_limits.started_at<=CURRENT_TIMESTAMP-interval '1 minute'
			THEN 1 ELSE open_in_limits.used+1 END
		WHERE open_in_limits.used<20 OR open_in_limits.started_at<=CURRENT_TIMESTAMP-interval '1 minute'`, key[:])
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count != 0, err
}

func (s *Service) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		err := s.prune(ctx)
		if err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "could not expire Open in Overleaf requests")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) prune(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM syntrofic_tex.open_in_resumes WHERE expires_at<=CURRENT_TIMESTAMP`); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM syntrofic_tex.open_in_limits WHERE started_at<=CURRENT_TIMESTAMP-interval '2 minutes'`)
	return err
}
