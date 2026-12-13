package projects

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/objectid"
)

const (
	guestLifetime = 24 * time.Hour
	guestIssuer   = "syntrofic:project-guest"
	guestModern   = "modern"
	guestRead     = "legacy-read"
	guestEdit     = "legacy-edit"
)

type guestSettings struct {
	secure, edit bool
}

// ConfigureGuestSharing applies the project's upstream anonymous link policy.
// Modern reusable links grant guest read access. Legacy edit links require
// an explicit deployment setting for guest editing.
func (s *Service) ConfigureGuestSharing(secureCookies, allowLegacyGuestEdit bool) {
	s.sharing.guest = guestSettings{secure: secureCookies, edit: allowLegacyGuestEdit}
}

func (s *Service) guestCookieName(projectID string) string {
	prefix := ""
	if s.sharing.guest.secure {
		prefix = "__Host-"
	}
	return prefix + "syntrofic_tex_guest_" + projectID
}

func (s *Service) guestCookie(r *http.Request, projectID string) string {
	if !objectid.Valid(projectID) || !s.SharesEnabled() {
		return ""
	}
	cookie, err := r.Cookie(s.guestCookieName(projectID))
	if err != nil || !validInviteToken(cookie.Value) {
		return ""
	}
	return cookie.Value
}

func (s *Service) writeGuestCookie(w http.ResponseWriter, projectID, cookie string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name: s.guestCookieName(projectID), Value: cookie, Path: "/",
		Secure: s.sharing.guest.secure, HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Expires: expires.UTC(),
	})
}

func guestRouteProject(requestPath string) string {
	for _, prefix := range []string{"/project/", "/Project/", "/download/project/"} {
		if rest, ok := strings.CutPrefix(requestPath, prefix); ok {
			id, _, _ := strings.Cut(rest, "/")
			return id
		}
	}
	return ""
}

// GuestMiddleware resolves only project routes. Dashboard, user account and
// external link redemption endpoints keep their ordinary account scope.
func (s *Service) GuestMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := auth.UserID(r.Context()); ok {
			next.ServeHTTP(w, r)
			return
		}
		projectID := guestRouteProject(r.URL.Path)
		if cookie := s.guestCookie(r, projectID); cookie != "" {
			guest, err := s.ResolveProjectGuest(r.Context(), r, projectID)
			if err == nil {
				r = r.WithContext(auth.WithProjectGuest(r.Context(), guest, cookie))
			} else if !errors.Is(err, ErrNotFound) {
				http.Error(w, "Project access is unavailable", http.StatusServiceUnavailable)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// ResolveProjectGuest revalidates the cookie for a project. Socket upgrades and
// connected editors use it because their transport URLs omit the project ID.
func (s *Service) ResolveProjectGuest(ctx context.Context, r *http.Request, projectID string) (auth.ProjectGuest, error) {
	guest := auth.ProjectGuest{ProjectID: projectID}
	cookie := s.guestCookie(r, projectID)
	if cookie == "" {
		return guest, ErrNotFound
	}
	digest := sha256.Sum256([]byte(cookie))
	err := s.db.QueryRowContext(ctx, `SELECT g.user_id,m.role FROM syntrofic_tex.project_guest_grants g
		JOIN syntrofic_tex.project_members m ON (m.project_id,m.user_id)=(g.project_id,g.user_id)
		WHERE g.project_id=$1 AND g.cookie_hash=$2 AND g.expires_at > CURRENT_TIMESTAMP
		AND syntrofic_tex.project_membership_active(g.project_id,g.user_id)
		AND (g.link_kind<>'legacy-edit' OR $3)`, projectID, digest[:], s.sharing.guest.edit).Scan(&guest.UserID, &guest.Role)
	return guest, notFound(err)
}

// HasPublicSharingLink is used by the anonymous upstream share landing page.
// The secret fragment is checked separately by its validate request.
func (s *Service) HasPublicSharingLink(ctx context.Context, projectID string) (bool, error) {
	if !s.SharesEnabled() || !objectid.Valid(projectID) {
		return false, nil
	}
	var enabled bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM syntrofic_tex.project_sharing_links l JOIN syntrofic_tex.projects p ON p.id=l.project_id
		WHERE l.project_id=$1 AND l.role IS NOT NULL AND p.deleted_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM syntrofic_tex.project_legacy_links WHERE project_id=$1 AND enabled))`, projectID).Scan(&enabled)
	return enabled, err
}

func (s *Service) grantModernGuest(w http.ResponseWriter, r *http.Request, projectID, linkToken string) error {
	if !validSharingToken(linkToken) {
		return ErrNotFound
	}
	return s.issueGuest(w, r, projectID, guestModern, "readOnly", func(tx *sql.Tx) error {
		link, err := s.loadSharingLink(r.Context(), tx, projectID)
		if err != nil {
			return err
		}
		if link.role == "" || !s.matchesSharingToken(projectID, link, linkToken) {
			return ErrNotFound
		}
		var legacyEnabled bool
		if err := tx.QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM syntrofic_tex.project_legacy_links
			WHERE project_id=$1 AND enabled)`, projectID).Scan(&legacyEnabled); err != nil {
			return err
		}
		if legacyEnabled {
			return ErrNotFound
		}
		return nil
	})
}

func (s *Service) grantLegacyGuest(w http.ResponseWriter, r *http.Request, token string, readOnly bool) (legacyGrant, error) {
	projectID, err := s.legacyProject(r.Context(), s.db, token, readOnly)
	if err != nil {
		return legacyGrant{}, err
	}
	kind, role := guestRead, "readOnly"
	if !readOnly {
		kind, role = guestEdit, "readAndWrite"
	}
	err = s.issueGuest(w, r, projectID, kind, role, func(tx *sql.Tx) error {
		id, err := s.legacyProject(r.Context(), tx, token, readOnly)
		if err == nil && id != projectID {
			return ErrNotFound
		}
		return err
	})
	return legacyGrant{Redirect: "/project/" + projectID, GrantAnonymousAccess: role}, err
}

func (s *Service) issueGuest(w http.ResponseWriter, r *http.Request, projectID, kind, role string, validate func(*sql.Tx) error) error {
	if !s.SharesEnabled() || !objectid.Valid(projectID) || kind == guestEdit && !s.sharing.guest.edit {
		return ErrNotFound
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return ErrForbidden
	}
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var parent string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM syntrofic_tex.projects WHERE id=$1 AND deleted_at IS NULL FOR KEY SHARE`, projectID).Scan(&parent); err != nil {
		return notFound(err)
	}
	if err := validate(tx); err != nil {
		return err
	}
	var rotated bool
	if cookie := s.guestCookie(r, projectID); cookie != "" {
		digest := sha256.Sum256([]byte(cookie))
		var currentID, currentKind string
		var expires time.Time
		err := tx.QueryRowContext(ctx, `SELECT user_id,link_kind,expires_at FROM syntrofic_tex.project_guest_grants
			WHERE project_id=$1 AND cookie_hash=$2`, projectID, digest[:]).Scan(&currentID, &currentKind, &expires)
		if err == nil && currentKind == kind && expires.After(time.Now()) {
			return tx.Commit()
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if currentID != "" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_members WHERE project_id=$1 AND user_id=$2`, projectID, currentID); err != nil {
				return err
			}
			rotated = true
		}
	}
	userID, token := id(), newInviteToken()
	if _, err := tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.users (id,issuer,subject) VALUES ($1,$2,$1)`, userID, guestIssuer); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_members (project_id,user_id,role) VALUES ($1,$2,$3)`, projectID, userID, role); err != nil {
		return err
	}
	digest := sha256.Sum256([]byte(token))
	var expires time.Time
	if err := tx.QueryRowContext(ctx, `INSERT INTO syntrofic_tex.project_guest_grants (project_id,user_id,cookie_hash,link_kind,expires_at)
		VALUES ($1,$2,$3,$4,CURRENT_TIMESTAMP+($5*INTERVAL '1 second')) RETURNING expires_at`, projectID, userID, digest[:], kind, guestLifetime.Seconds()).Scan(&expires); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.writeGuestCookie(w, projectID, token, expires)
	if rotated {
		s.publishMembership(projectID, MembershipChange{GuestsChanged: true})
	}
	s.pruneExpiredGuests(ctx)
	return nil
}

func (s *Service) pruneExpiredGuests(ctx context.Context) {
	_, _ = s.db.ExecContext(ctx, `WITH expired AS (
		SELECT g.project_id,g.user_id FROM syntrofic_tex.project_guest_grants g
		JOIN syntrofic_tex.project_members member ON (member.project_id,member.user_id)=(g.project_id,g.user_id)
		WHERE g.expires_at <= CURRENT_TIMESTAMP ORDER BY g.expires_at LIMIT 32 FOR UPDATE OF member SKIP LOCKED
	)
	DELETE FROM syntrofic_tex.project_members m USING expired e WHERE (m.project_id,m.user_id)=(e.project_id,e.user_id)`)
	_, _ = s.db.ExecContext(ctx, `WITH old AS (
		SELECT u.id FROM syntrofic_tex.users u WHERE u.issuer='syntrofic:project-guest'
		AND u.created_at < CURRENT_TIMESTAMP-INTERVAL '2 days'
		AND NOT EXISTS (SELECT 1 FROM syntrofic_tex.project_guest_grants WHERE user_id=u.id)
		ORDER BY u.created_at LIMIT 16 FOR UPDATE OF u SKIP LOCKED
	)
	DELETE FROM syntrofic_tex.users u USING old WHERE u.id=old.id`)
}

func revokeGuestLinks(ctx context.Context, tx *sql.Tx, projectID string, kinds ...string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_members m USING syntrofic_tex.project_guest_grants g
		WHERE g.project_id=$1 AND g.link_kind=ANY($2::text[]) AND (m.project_id,m.user_id)=(g.project_id,g.user_id) AND m.role<>'owner'`, projectID, kinds)
	return err
}
