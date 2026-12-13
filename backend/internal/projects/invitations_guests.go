package projects

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/url"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

var (
	errInvitationDelivery = errors.New("project invitation email is unavailable")
	errSharingRateLimited = errors.New("too many project sharing requests")
)

type MembershipChange struct {
	Members        bool     `json:"members,omitempty"`
	Invites        bool     `json:"invites,omitempty"`
	AccessRequests bool     `json:"accessRequests,omitempty"`
	RevokedUser    string   `json:"-"`
	ReconnectUsers []string `json:"-"`
	PublicAccess   string   `json:"-"`
	GuestsChanged  bool     `json:"-"`
	Deleted        bool     `json:"-"`
}

type sharingSettings struct {
	linkKey []byte
	mail    func(context.Context, projectMail) error
	publish func(string, MembershipChange)
	guest   guestSettings
}

// ConfigureSharing must run before registering the project service. A sharing
// key is sufficient for reusable links. Email invites also need SMTP delivery.
func (s *Service) ConfigureSharing(key string, smtp InvitationMailConfig, publish func(string, MembershipChange)) error {
	var settings sharingSettings
	if key != "" {
		secret, err := base64.RawURLEncoding.DecodeString(key)
		if err != nil || len(secret) != 32 {
			return errors.New("sharing key must contain 32 base64url-encoded bytes")
		}
		settings.linkKey = secret
	}
	if smtp.Address != "" || smtp.From != "" || smtp.Username != "" || smtp.Password != "" {
		send, err := smtp.invitationMailer()
		if err != nil {
			return err
		}
		settings.mail = send
	}
	settings.publish = publish
	s.sharing = settings
	return nil
}

func (s *Service) publishMembership(projectID string, change MembershipChange) {
	if s.sharing.publish != nil {
		s.sharing.publish(projectID, change)
	}
}

func normalizeInviteEmail(email string) (string, bool) {
	value := strings.TrimSpace(email)
	address, err := mail.ParseAddress(value)
	if err != nil || address.Address != value || len(value) > 254 || strings.ContainsAny(value, "\r\n") {
		return "", false
	}
	return strings.ToLower(value), true
}

func roleRank(role string) int {
	switch role {
	case "owner":
		return 4
	case "readAndWrite":
		return 3
	case "review":
		return 2
	case "readOnly":
		return 1
	default:
		return 0
	}
}

func collaborationRole(role string) bool {
	return roleRank(role) > 0 && role != "owner"
}

func newInviteToken() string {
	var key [32]byte
	rand.Read(key[:])
	return base64.RawURLEncoding.EncodeToString(key[:])
}

func validInviteToken(token string) bool {
	if len(token) != 43 {
		return false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(token)
	return err == nil && len(decoded) == 32
}

func ownerRole(role string) bool { return role == "owner" }

func readInvites(ctx context.Context, tx *sql.Tx, projectID string) ([]ProjectInvite, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, email, role FROM syntrofic_tex.project_invites
		WHERE project_id=$1 AND expires_at > CURRENT_TIMESTAMP ORDER BY email, id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	invites := []ProjectInvite{}
	for rows.Next() {
		var invite ProjectInvite
		if err := rows.Scan(&invite.ID, &invite.Email, &invite.Privileges); err != nil {
			return nil, err
		}
		invites = append(invites, invite)
	}
	return invites, rows.Err()
}

var errInviteSelf = errors.New("cannot invite yourself")

// writeInvite serializes issuance, replacement and acceptance on the project
// row. Mail goes out after the database commit and can be resent if it fails.
func (s *Service) writeInvite(ctx context.Context, userID, projectID, previousID, email, role string) (ProjectInvite, error) {
	var invite ProjectInvite
	if previousID != "" && !kernel.ValidObjectID(previousID) {
		return invite, ErrNotFound
	}
	token := newInviteToken()
	hash := sha256.Sum256([]byte(token))
	var projectName string
	err := s.modify(ctx, userID, projectID, ownerRole, func(tx *sql.Tx) error {
		var ownerID string
		if err := tx.QueryRowContext(ctx, `SELECT name, owner_id FROM syntrofic_tex.projects WHERE id=$1`, projectID).Scan(&projectName, &ownerID); err != nil {
			return err
		}
		ownerProf, ok, err := iam.LookupProfile(ctx, tx, ownerID)
		if err != nil {
			return err
		}
		if !ok {
			return sql.ErrNoRows
		}
		ownerEmail := ownerProf.Email
		if previousID != "" {
			err := tx.QueryRowContext(ctx, `SELECT email, role FROM syntrofic_tex.project_invites
				WHERE id=$1 AND project_id=$2 AND expires_at > CURRENT_TIMESTAMP`, previousID, projectID).Scan(&email, &role)
			if err != nil {
				return notFound(err)
			}
		}
		if strings.EqualFold(email, ownerEmail) {
			return errInviteSelf
		}
		if err := s.checkCollaboratorLimit(ctx, tx, projectID, "", email, role, true); err != nil {
			return err
		}
		if s.sharing.mail == nil {
			return errInvitationDelivery
		}
		if err := consumeSharingLimit(ctx, tx, "invite", projectID, "", 10, 100); err != nil {
			return err
		}
		if err := consumeSharingLimit(ctx, tx, "invite", "", userID, 30, 200); err != nil {
			return err
		}
		invite = ProjectInvite{ID: id(), Email: email, Privileges: role}
		_, err = tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_invites
			(id, project_id, email, role, token_hash, expires_at)
			VALUES ($1,$2,$3,$4,$5,CURRENT_TIMESTAMP + INTERVAL '30 days')
			ON CONFLICT (project_id,email) DO UPDATE SET id=EXCLUDED.id, role=EXCLUDED.role,
				token_hash=EXCLUDED.token_hash, expires_at=EXCLUDED.expires_at`,
			invite.ID, projectID, email, role, hash[:])
		return err
	})
	if err != nil {
		return ProjectInvite{}, err
	}
	s.publishMembership(projectID, MembershipChange{Invites: true})
	if err := s.sharing.mail(ctx, projectMail{
		to: email, subject: "Syntrofic TeX project invitation", text: "You have been invited to join " + oneLine(projectName) + " on Syntrofic TeX.",
		path: "/project/" + projectID + "/invite/token/" + token,
	}); err != nil {
		return ProjectInvite{}, errInvitationDelivery
	}
	if s.db != nil {
		if recipientID, err := iam.FindVerifiedUserByEmail(ctx, s.db, email); err == nil && recipientID != "" {
			_ = s.CreateNotification(ctx, recipientID, "project-invite:"+projectID, "notification_project_invite", map[string]any{
				"projectId": projectID, "projectName": oneLine(projectName), "token": token,
			})
		}
	}
	return invite, nil
}

func consumeSharingLimit(ctx context.Context, tx *sql.Tx, kind, projectID, userID string, minutes, limit int) error {
	result, err := tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_mail_limits (kind,project_id,user_id)
		VALUES ($1,NULLIF($2,''),NULLIF($3,'')) ON CONFLICT (kind,project_id,user_id) DO UPDATE SET
			used=CASE WHEN project_mail_limits.started_at <= CURRENT_TIMESTAMP - make_interval(mins=>$4) THEN 1 ELSE project_mail_limits.used+1 END,
			started_at=CASE WHEN project_mail_limits.started_at <= CURRENT_TIMESTAMP - make_interval(mins=>$4) THEN CURRENT_TIMESTAMP ELSE project_mail_limits.started_at END
		WHERE project_mail_limits.used<$5 OR project_mail_limits.started_at <= CURRENT_TIMESTAMP - make_interval(mins=>$4)`,
		kind, projectID, userID, minutes, limit)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		return errSharingRateLimited
	}
	return err
}

func (s *Service) revokeInvite(ctx context.Context, userID, projectID, inviteID string) error {
	if !kernel.ValidObjectID(inviteID) {
		return ErrNotFound
	}
	err := s.modify(ctx, userID, projectID, ownerRole, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_invites WHERE project_id=$1 AND id=$2`, projectID, inviteID)
		return err
	})
	if err == nil {
		s.publishMembership(projectID, MembershipChange{Invites: true})
	}
	return err
}

type InvitationPreview struct {
	ProjectName string
	Member      bool
}

// PreviewInvitation resolves the signed-in invite page. It never returns
// the target address or project metadata to a different account.
func (s *Service) PreviewInvitation(ctx context.Context, userID, projectID, token string) (InvitationPreview, error) {
	if !kernel.ValidObjectID(projectID) || !validInviteToken(token) {
		return InvitationPreview{}, ErrNotFound
	}
	var view InvitationPreview
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM syntrofic_tex.project_members WHERE project_id=$1 AND user_id=$2
		AND syntrofic_tex.project_membership_active(project_id,user_id))`, projectID, userID).Scan(&view.Member)
	if err != nil || view.Member {
		return view, err
	}
	prof, ok, err := iam.LookupProfile(ctx, s.db, userID)
	if err != nil {
		return view, err
	}
	if !ok || !prof.EmailVerified || prof.Email == "" {
		return view, ErrNotFound
	}
	hash := sha256.Sum256([]byte(token))
	err = s.db.QueryRowContext(ctx, `SELECT p.name FROM syntrofic_tex.project_invites i
		JOIN syntrofic_tex.projects p ON p.id=i.project_id
		WHERE i.project_id=$1 AND i.token_hash=$2 AND i.expires_at > CURRENT_TIMESTAMP AND p.deleted_at IS NULL AND i.email=lower($3)`,
		projectID, hash[:], prof.Email).Scan(&view.ProjectName)
	return view, notFound(err)
}

func (s *Service) acceptInvite(ctx context.Context, userID, projectID, token string, reusable bool) error {
	if !kernel.ValidObjectID(projectID) || reusable && !validSharingToken(token) || !reusable && !validInviteToken(token) {
		return ErrNotFound
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var lockedID string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM syntrofic_tex.projects WHERE id=$1 AND deleted_at IS NULL FOR UPDATE`, projectID).Scan(&lockedID); err != nil {
		return notFound(err)
	}
	var role, inviteID string
	if reusable {
		var legacyEnabled bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM syntrofic_tex.project_legacy_links WHERE project_id=$1 AND enabled)`, projectID).Scan(&legacyEnabled); err != nil {
			return err
		}
		if legacyEnabled {
			return ErrNotFound
		}
		link, err := s.loadSharingLink(ctx, tx, projectID)
		if err != nil {
			return err
		}
		if link.role == "" || !s.matchesSharingToken(projectID, link, token) {
			return ErrNotFound
		}
		role = link.role
	} else {
		prof, ok, err := iam.LookupProfile(ctx, tx, userID)
		if err != nil {
			return err
		}
		if !ok || !prof.EmailVerified || prof.Email == "" {
			return ErrNotFound
		}
		hash := sha256.Sum256([]byte(token))
		err = tx.QueryRowContext(ctx, `SELECT id, role FROM syntrofic_tex.project_invites
			WHERE project_id=$1 AND token_hash=$2 AND expires_at > CURRENT_TIMESTAMP AND email=lower($3)`,
			projectID, hash[:], prof.Email).Scan(&inviteID, &role)
		if err != nil {
			return notFound(err)
		}
	}
	var currentRole string
	err = tx.QueryRowContext(ctx, `SELECT role FROM syntrofic_tex.project_members WHERE project_id=$1 AND user_id=$2`, projectID, userID).Scan(&currentRole)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	change := MembershipChange{Invites: !reusable}
	if role != "readOnly" {
		if err := s.checkCollaboratorLimit(ctx, tx, projectID, userID, "", role, false); err != nil {
			return err
		}
	}
	if roleRank(role) >= roleRank(currentRole) {
		converted, err := makeLegacyMemberDirect(ctx, tx, projectID, userID)
		if err != nil {
			return err
		}
		if converted {
			change.Members = true
			change.ReconnectUsers = []string{userID}
		}
	}
	if roleRank(role) > roleRank(currentRole) {
		if _, err := tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_members (project_id,user_id,role) VALUES ($1,$2,$3)
			ON CONFLICT (project_id,user_id) DO UPDATE SET role=EXCLUDED.role`, projectID, userID, role); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_access_requests WHERE project_id=$1 AND user_id=$2
			AND (role=$3 OR $3='readAndWrite')`, projectID, userID, role)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		change.AccessRequests = count > 0
		change.Members = true
		if currentRole != "" {
			change.ReconnectUsers = []string{userID}
		}
	}
	if inviteID != "" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_invites WHERE id=$1`, inviteID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if change.Members || change.Invites {
		s.publishMembership(projectID, change)
	}
	return nil
}

func (s *Service) checkCollaboratorLimit(ctx context.Context, tx *sql.Tx, projectID, targetUserID, replacingEmail, role string, includeInvites bool) error {
	if role == "readOnly" || role == "owner" || role == "" {
		return nil
	}
	features, err := FeaturesForProject(ctx, tx, projectID, s.compile.CompileTimeoutSeconds())
	if err != nil {
		return notFound(err)
	}
	if features.Collaborators < 0 {
		return nil
	}
	if targetUserID != "" {
		var alreadyEditor bool
		if err := tx.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM syntrofic_tex.project_members m
				 WHERE m.project_id=$1 AND m.user_id=$2 AND m.role NOT IN ('owner','readOnly')
				   AND NOT EXISTS (SELECT 1 FROM syntrofic_tex.project_legacy_members l WHERE l.project_id=m.project_id AND l.user_id=m.user_id)
				   AND NOT EXISTS (SELECT 1 FROM syntrofic_tex.project_guest_grants g WHERE g.project_id=m.project_id AND g.user_id=m.user_id)
			)`, projectID, targetUserID).Scan(&alreadyEditor); err != nil {
			return err
		}
		if alreadyEditor {
			return nil
		}
	}
	var activeEditors int
	if err := tx.QueryRowContext(ctx, `
		SELECT count(*) FROM syntrofic_tex.project_members m
		 WHERE m.project_id=$1 AND m.role NOT IN ('owner','readOnly')
		   AND NOT EXISTS (SELECT 1 FROM syntrofic_tex.project_legacy_members l WHERE l.project_id=m.project_id AND l.user_id=m.user_id)
		   AND NOT EXISTS (SELECT 1 FROM syntrofic_tex.project_guest_grants g WHERE g.project_id=m.project_id AND g.user_id=m.user_id)`,
		projectID).Scan(&activeEditors); err != nil {
		return err
	}
	pendingInvites := 0
	if includeInvites {
		if err := tx.QueryRowContext(ctx, `
			SELECT count(*) FROM syntrofic_tex.project_invites
			 WHERE project_id=$1 AND role<>'readOnly' AND expires_at > CURRENT_TIMESTAMP
			   AND ($2 = '' OR email <> lower($2))`,
			projectID, strings.TrimSpace(replacingEmail)).Scan(&pendingInvites); err != nil {
			return err
		}
	}
	if activeEditors+pendingInvites >= features.Collaborators {
		return ErrForbidden
	}
	return nil
}

type InvitationMailConfig struct {
	SiteURL  string
	Address  string
	Username string
	Password string
	From     string
}

type projectMail struct {
	to, subject, text, path string
}

func (cfg InvitationMailConfig) invitationMailer() (func(context.Context, projectMail) error, error) {
	host, port, err := net.SplitHostPort(cfg.Address)
	if err != nil || host == "" || port == "" {
		return nil, errors.New("invitation SMTP address must contain host and port")
	}
	from, ok := normalizeInviteEmail(cfg.From)
	if !ok || (cfg.Username == "") != (cfg.Password == "") {
		return nil, errors.New("invalid SMTP sender or credentials")
	}
	loopback := host == "localhost" || net.ParseIP(host).IsLoopback()
	site, err := url.Parse(cfg.SiteURL)
	if err != nil || site.Host == "" || site.User != nil || site.RawQuery != "" || site.Fragment != "" ||
		(site.Path != "" && site.Path != "/") || (site.Scheme != "https" && (site.Scheme != "http" || !loopback)) {
		return nil, errors.New("invitation public URL must be an HTTPS origin")
	}
	site.Path = ""
	return func(ctx context.Context, message projectMail) error {
		to, valid := normalizeInviteEmail(message.to)
		if !valid {
			return errors.New("invalid mail recipient")
		}
		if message.path != "" {
			message.text += "\r\n\r\n" + site.String() + message.path
		}
		body, err := buildProjectMail(from, to, message)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		dialer := &net.Dialer{}
		tlsConfig := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
		var conn net.Conn
		if port == "465" {
			conn, err = (&tls.Dialer{NetDialer: dialer, Config: tlsConfig}).DialContext(ctx, "tcp", cfg.Address)
		} else {
			conn, err = dialer.DialContext(ctx, "tcp", cfg.Address)
		}
		if err != nil {
			return err
		}
		defer conn.Close()
		stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
		defer stop()
		client, err := smtp.NewClient(conn, host)
		if err != nil {
			return err
		}
		defer client.Close()
		if port != "465" {
			if supported, _ := client.Extension("STARTTLS"); supported {
				if err := client.StartTLS(tlsConfig); err != nil {
					return err
				}
			} else if !loopback || cfg.Username != "" {
				return errors.New("invitation SMTP relay must support TLS")
			}
		}
		if cfg.Username != "" {
			if err := client.Auth(smtp.PlainAuth("", cfg.Username, cfg.Password, host)); err != nil {
				return err
			}
		}
		if err := client.Mail(from); err != nil {
			return err
		}
		if err := client.Rcpt(to); err != nil {
			return err
		}
		data, err := client.Data()
		if err != nil {
			return err
		}
		if _, err := data.Write(body); err != nil {
			return err
		}
		if err := data.Close(); err != nil {
			return err
		}
		// Closing the completed DATA transaction confirmed delivery. A server
		// going away before QUIT does not require a duplicate delivery.
		_ = client.Quit()
		return nil
	}, nil
}

func buildProjectMail(from, to string, mail projectMail) ([]byte, error) {
	var message bytes.Buffer
	_, _ = fmt.Fprintf(&message, "From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n", from, to, oneLine(mail.subject))
	encoder := quotedprintable.NewWriter(&message)
	if _, err := fmt.Fprint(encoder, mail.text+"\r\n"); err != nil {
		return nil, err
	}
	return message.Bytes(), encoder.Close()
}

func oneLine(text string) string {
	return strings.NewReplacer("\r", " ", "\n", " ").Replace(text)
}

const (
	guestLifetime = 24 * time.Hour
	guestIssuer   = iam.GuestIssuer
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
	if !kernel.ValidObjectID(projectID) || !s.SharesEnabled() {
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
		if _, ok := iam.UserID(r.Context()); ok {
			next.ServeHTTP(w, r)
			return
		}
		projectID := guestRouteProject(r.URL.Path)
		if cookie := s.guestCookie(r, projectID); cookie != "" {
			guest, err := s.ResolveProjectGuest(r.Context(), r, projectID)
			if err == nil {
				r = r.WithContext(iam.WithProjectGuest(r.Context(), guest, cookie))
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
func (s *Service) ResolveProjectGuest(ctx context.Context, r *http.Request, projectID string) (iam.ProjectGuest, error) {
	guest := iam.ProjectGuest{ProjectID: projectID}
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
	if !s.SharesEnabled() || !kernel.ValidObjectID(projectID) {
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
	if !s.SharesEnabled() || !kernel.ValidObjectID(projectID) || kind == guestEdit && !s.sharing.guest.edit {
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
	if err := iam.CreateGuestUserTx(ctx, tx, userID); err != nil {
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
	_ = postgres.ExecTx(ctx, s.db, func(tx *sql.Tx) error {
		candidates, err := iam.ListStaleGuestUserIDsTx(ctx, tx, 16)
		if err != nil || len(candidates) == 0 {
			return err
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT DISTINCT user_id FROM syntrofic_tex.project_guest_grants
			 WHERE user_id = ANY($1::text[])`, candidates)
		if err != nil {
			return err
		}
		inUse := map[string]bool{}
		for rows.Next() {
			var uid string
			if err := rows.Scan(&uid); err != nil {
				_ = rows.Close()
				return err
			}
			inUse[uid] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
		var stale []string
		for _, uid := range candidates {
			if !inUse[uid] {
				stale = append(stale, uid)
			}
		}
		return iam.DeleteUsersByIDTx(ctx, tx, stale)
	})
}

func revokeGuestLinks(ctx context.Context, tx *sql.Tx, projectID string, kinds ...string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_members m USING syntrofic_tex.project_guest_grants g
		WHERE g.project_id=$1 AND g.link_kind=ANY($2::text[]) AND (m.project_id,m.user_id)=(g.project_id,g.user_id) AND m.role<>'owner'`, projectID, kinds)
	return err
}

func (s *Service) registerGuestLinkRoutes(mux *http.ServeMux, userID func(*http.Request) (string, bool)) {
	register := func(pattern string, account endpoint, guest http.HandlerFunc) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Referrer-Policy", "no-referrer")
			w.Header().Set("Cache-Control", "private, no-store")
			if id, ok := userID(r); ok && invalidOwner(id) == nil {
				if err := account(w, r, id); err != nil {
					writeError(w, r, err)
				}
				return
			}
			guest(w, r)
		})
	}
	register("POST /project/{projectID}/share/validate", s.validateLinkHTTP, s.validateGuestLinkHTTP)
	register("POST /read/{legacyToken}/grant", s.grantLegacyHTTP(true), s.grantLegacyGuestHTTP(true))
	register("POST /{legacyToken}/grant", s.grantLegacyHTTP(false), s.grantLegacyGuestHTTP(false))
	for _, prefix := range []string{"/project", "/Project"} {
		mux.HandleFunc("GET "+prefix+"/{projectID}/sharing-updates", s.sharingUpdatesPageHTTP)
		mux.HandleFunc("POST "+prefix+"/{projectID}/sharing-updates/join", s.sharingUpdatesActionHTTP)
		mux.HandleFunc("POST "+prefix+"/{projectID}/sharing-updates/view", s.sharingUpdatesActionHTTP)
	}
}

func (s *Service) sharingUpdatesPageHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "private, no-store")
	projectID := r.PathValue("projectID")
	principal, ok := iam.ProjectUserID(r.Context(), projectID)
	if !ok || invalidOwner(principal) != nil {
		http.Redirect(w, r, "/login", http.StatusFound)
		return
	}
	if _, err := s.OpenProject(r.Context(), principal, projectID); err != nil {
		writeError(w, r, err)
		return
	}
	http.Redirect(w, r, "/project/"+url.PathEscape(projectID), http.StatusFound)
}

func (s *Service) sharingUpdatesActionHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "private, no-store")
	projectID := r.PathValue("projectID")
	principal, ok := iam.ProjectUserID(r.Context(), projectID)
	if !ok || invalidOwner(principal) != nil {
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return
	}
	if _, err := s.OpenProject(r.Context(), principal, projectID); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) validateGuestLinkHTTP(w http.ResponseWriter, r *http.Request) {
	var input tokenInput
	if err := readJSON(w, r, &input); err != nil {
		writeError(w, r, err)
		return
	}
	err := s.grantModernGuest(w, r, r.PathValue("projectID"), input.Token)
	if err != nil && !errors.Is(err, ErrNotFound) {
		writeError(w, r, err)
		return
	}
	_ = writeJSON(w, linkValidation{Valid: err == nil, Redirect: err == nil})
}

func (s *Service) grantLegacyGuestHTTP(readOnly bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input legacyGrantInput
		if err := readJSON(w, r, &input); err != nil {
			writeError(w, r, err)
			return
		}
		token := r.PathValue("legacyToken")
		if !s.SharesEnabled() || !ValidLegacyShareToken(token, readOnly) {
			writeError(w, r, ErrNotFound)
			return
		}
		if !readOnly && !s.sharing.guest.edit {
			login := "/login?" + url.Values{"redir": {"/" + token}}.Encode()
			_ = writeJSON(w, legacyGrant{Redirect: login, AnonWriteAccessDenied: true})
			return
		}
		response, err := s.grantLegacyGuest(w, r, token, readOnly)
		if err != nil {
			writeError(w, r, err)
			return
		}
		_ = writeJSON(w, response)
	}
}
