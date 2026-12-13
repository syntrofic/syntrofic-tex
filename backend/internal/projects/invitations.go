package projects

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
	"github.com/syntrofic/syntrofic-tex/backend/internal/objectid"
	"net/mail"
	"strings"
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
	if previousID != "" && !objectid.Valid(previousID) {
		return invite, ErrNotFound
	}
	token := newInviteToken()
	hash := sha256.Sum256([]byte(token))
	var projectName string
	err := s.modify(ctx, userID, projectID, ownerRole, func(tx *sql.Tx) error {
		var ownerEmail string
		if err := tx.QueryRowContext(ctx, `SELECT p.name,u.email FROM syntrofic_tex.projects p
			JOIN syntrofic_tex.users u ON u.id=p.owner_id WHERE p.id=$1`, projectID).Scan(&projectName, &ownerEmail); err != nil {
			return err
		}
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
		_, err := tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_invites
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
	if s.notify != nil {
		var recipientID string
		if err := s.db.QueryRowContext(ctx, `
			SELECT id FROM syntrofic_tex.users
			 WHERE lower(email) = lower($1) AND email_verified AND NOT suspended AND issuer <> $2
			 ORDER BY last_logged_in DESC NULLS LAST, id LIMIT 1`, email, guestIssuer).Scan(&recipientID); err == nil && recipientID != "" {
			_ = s.notify(ctx, recipientID, "project-invite:"+projectID, "notification_project_invite", map[string]any{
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
	if !objectid.Valid(inviteID) {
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
	if !objectid.Valid(projectID) || !validInviteToken(token) {
		return InvitationPreview{}, ErrNotFound
	}
	var view InvitationPreview
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM syntrofic_tex.project_members WHERE project_id=$1 AND user_id=$2
		AND syntrofic_tex.project_membership_active(project_id,user_id))`, projectID, userID).Scan(&view.Member)
	if err != nil || view.Member {
		return view, err
	}
	hash := sha256.Sum256([]byte(token))
	err = s.db.QueryRowContext(ctx, `SELECT p.name FROM syntrofic_tex.project_invites i
		JOIN syntrofic_tex.projects p ON p.id=i.project_id
		JOIN syntrofic_tex.users u ON u.id=$2 AND u.email_verified AND lower(u.email)=i.email
		WHERE i.project_id=$1 AND i.token_hash=$3 AND i.expires_at > CURRENT_TIMESTAMP AND p.deleted_at IS NULL`, projectID, userID, hash[:]).Scan(&view.ProjectName)
	return view, notFound(err)
}

func (s *Service) acceptInvite(ctx context.Context, userID, projectID, token string, reusable bool) error {
	if !objectid.Valid(projectID) || reusable && !validSharingToken(token) || !reusable && !validInviteToken(token) {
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
		hash := sha256.Sum256([]byte(token))
		err := tx.QueryRowContext(ctx, `SELECT i.id, i.role FROM syntrofic_tex.project_invites i
			JOIN syntrofic_tex.users u ON u.id=$2 AND u.email_verified AND lower(u.email)=i.email
			WHERE i.project_id=$1 AND i.token_hash=$3 AND i.expires_at > CURRENT_TIMESTAMP`, projectID, userID, hash[:]).Scan(&inviteID, &role)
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
	features, err := accountfeatures.ForProject(ctx, tx, projectID, s.compile.CompileTimeoutSeconds())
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
