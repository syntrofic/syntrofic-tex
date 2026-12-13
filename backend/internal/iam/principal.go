package iam

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
)

// AuthMethod identifies how the current Principal was authenticated.
type AuthMethod uint8

const (
	AuthAnonymous AuthMethod = iota
	AuthSession
	AuthPAT
	AuthProjectGuest
)

// Principal represents the unified caller identity, CSRF/session material, and
// site-level role flags resolved for a request.
type Principal struct {
	UserID         string
	Email          string
	FirstName      string
	LastName       string
	Method         AuthMethod
	GuestProjectID string
	GuestRole      string
	CSRFToken      string
	SessionHash    []byte
	ClientIP       string
	IsSiteAdmin    bool
	IsTemplateMgr  bool
}

type principalContextKey struct{}

// WithPrincipal attaches p to ctx.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalContextKey{}, p)
}

// FromContext resolves the active Principal from ctx. When middleware did not attach
// a dedicated Principal explicitly (e.g. guest middleware or unit tests), it derives
// one cleanly from sessionContextKey / projectGuestKey / clientIPContextKey.
func FromContext(ctx context.Context) (Principal, bool) {
	if p, ok := ctx.Value(principalContextKey{}).(Principal); ok && p.UserID != "" {
		return p, true
	}
	ip := ClientIPFromContext(ctx)
	if data, ok := ctx.Value(sessionContextKey{}).(sessionData); ok && data.user.ID != "" {
		return Principal{
			UserID:      data.user.ID,
			Email:       data.user.Email,
			FirstName:   data.user.FirstName,
			LastName:    data.user.LastName,
			Method:      AuthSession,
			CSRFToken:   data.csrf,
			SessionHash: append([]byte(nil), data.hash...),
			ClientIP:    ip,
		}, true
	}
	if guest, ok := ctx.Value(projectGuestKey{}).(ProjectGuest); ok && guest.UserID != "" {
		return Principal{
			UserID:         guest.UserID,
			Method:         AuthProjectGuest,
			GuestProjectID: guest.ProjectID,
			GuestRole:      guest.Role,
			CSRFToken:      guest.csrf,
			ClientIP:       ip,
		}, true
	}
	return Principal{ClientIP: ip}, false
}

// RequireSignedIn returns the authenticated non-guest Principal or ErrNoActiveSession.
func RequireSignedIn(ctx context.Context) (Principal, error) {
	p, ok := FromContext(ctx)
	if !ok || p.Method == AuthProjectGuest {
		return Principal{}, ErrNoActiveSession
	}
	return p, nil
}

// ParseRoleIDs parses whitespace- or comma-separated 24-hex user IDs into a
// deduplicated ordered slice and lookup set.
func ParseRoleIDs(raw string) ([]string, map[string]bool, error) {
	set := make(map[string]bool)
	list := []string{}
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '\n' || r == ' ' || r == '\t' || r == '\r'
	}) {
		if !kernel.ValidObjectID(part) {
			return nil, nil, errors.New("role user IDs must be local 24-character hexadecimal account IDs")
		}
		if !set[part] {
			set[part] = true
			list = append(list, part)
		}
	}
	return list, set, nil
}

// ConfigureRoles configures site administrator and template manager ID sets on s.
func (s *Service) ConfigureRoles(adminIDs, templateManagerIDs string) error {
	_, admins, err := ParseRoleIDs(adminIDs)
	if err != nil {
		return err
	}
	_, managers, err := ParseRoleIDs(templateManagerIDs)
	if err != nil {
		return err
	}
	s.adminIDs = admins
	s.templateManagerIDs = managers
	return nil
}

// IsAdmin reports whether userID is configured as a site administrator.
func (s *Service) IsAdmin(userID string) bool {
	return s != nil && s.adminIDs[userID]
}

// IsTemplateManager reports whether userID is configured as a template manager or site admin.
func (s *Service) IsTemplateManager(userID string) bool {
	return s != nil && (s.templateManagerIDs[userID] || s.adminIDs[userID])
}

// AdminIDsString returns the configured site administrator user IDs joined by commas.
func (s *Service) AdminIDsString() string {
	if s == nil || len(s.adminIDs) == 0 {
		return ""
	}
	ids := make([]string, 0, len(s.adminIDs))
	for id := range s.adminIDs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return strings.Join(ids, ",")
}

// MergedTemplateManagerIDs returns validated template manager and site admin IDs joined by commas.
func (s *Service) MergedTemplateManagerIDs() string {
	if s == nil {
		return ""
	}
	set := make(map[string]struct{}, len(s.templateManagerIDs)+len(s.adminIDs))
	for id := range s.templateManagerIDs {
		set[id] = struct{}{}
	}
	for id := range s.adminIDs {
		set[id] = struct{}{}
	}
	if len(set) == 0 {
		return ""
	}
	ids := make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return strings.Join(ids, ",")
}

// RegisterFeatureRoutes mounts /editingSession/{projectID}, /user/features, and /system/features.
func RegisterFeatureRoutes(mux *http.ServeMux, db *sql.DB, userID func(*http.Request) (string, bool),
	features map[string]bool, aiAccess func(context.Context, string) (bool, error),
) {
	const maxTelemetryBytes = 64 << 10
	mux.HandleFunc("PUT /editingSession/{projectID}", func(w http.ResponseWriter, r *http.Request) {
		if _, signedIn := userID(r); !signedIn {
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		if _, err := io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, maxTelemetryBytes)); err != nil {
			http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("GET /user/features", func(w http.ResponseWriter, r *http.Request) {
		user, signedIn := userID(r)
		if !signedIn {
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		account, err := FeaturesForUser(r.Context(), db, user, DefaultCompileTimeout)
		if err != nil {
			http.Error(w, "user features unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "private, no-store")
		_ = json.NewEncoder(w).Encode(account)
	})
	mux.HandleFunc("GET /system/features", func(w http.ResponseWriter, r *http.Request) {
		user, signedIn := userID(r)
		if !signedIn {
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		ai, err := aiAccess(r.Context(), user)
		if err != nil {
			http.Error(w, "instance settings unavailable", http.StatusServiceUnavailable)
			return
		}
		account, err := FeaturesForUser(r.Context(), db, user, DefaultCompileTimeout)
		if err != nil {
			http.Error(w, "instance settings unavailable", http.StatusServiceUnavailable)
			return
		}
		userFeatures := maps.Clone(features)
		userFeatures["ai"] = ai
		userFeatures["githubSync"] = userFeatures["githubSync"] && account.GitHub
		userFeatures["gitlabSync"] = userFeatures["gitlabSync"] && account.GitLab
		userFeatures["giteaSync"] = userFeatures["giteaSync"] && account.Gitea
		userFeatures["dropbox"] = userFeatures["dropbox"] && account.Dropbox
		userFeatures["zotero"] = userFeatures["zotero"] && account.Zotero
		userFeatures["mendeley"] = userFeatures["mendeley"] && account.Mendeley
		userFeatures["gitBridge"] = userFeatures["gitBridge"] && account.GitBridge
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "private, no-store")
		_ = json.NewEncoder(w).Encode(userFeatures)
	})
}
