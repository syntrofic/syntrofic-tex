package projects

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"github.com/syntrofic/syntrofic-tex/backend/internal/objectid"
	"regexp"
)

type sharingLink struct {
	ID         string `json:"_id"`
	Token      string `json:"token"`
	Privileges any    `json:"privileges"`
	role       string
	imported   []byte
}

var importedSharingToken = regexp.MustCompile(`^[a-f0-9]{48}$`)

func validSharingToken(token string) bool {
	return validInviteToken(token) || importedSharingToken.MatchString(token)
}

func (s *Service) importedLinkDigest(projectID string, sourceDigest []byte) []byte {
	mac := hmac.New(sha256.New, s.sharing.linkKey)
	mac.Write([]byte("syntrofic-tex:imported-sharing-link:" + projectID + ":"))
	mac.Write(sourceDigest)
	return mac.Sum(nil)
}

func (s *Service) matchesSharingToken(projectID string, link sharingLink, token string) bool {
	if hmac.Equal([]byte(link.Token), []byte(token)) {
		return true
	}
	if len(link.imported) != sha256.Size || !importedSharingToken.MatchString(token) {
		return false
	}
	digest := hmac.New(sha256.New, []byte("overleaf-token-invite"))
	digest.Write([]byte(token))
	return hmac.Equal(link.imported, s.importedLinkDigest(projectID, digest.Sum(nil)))
}

// ImportReusableLink brings an offline snapshot's reusable link into a new
// project without fetching or decrypting any old bearer token.
func (s *Service) ImportReusableLink(ctx context.Context, tx *sql.Tx, projectID, linkID, role, tokenHMAC string, dryRun bool) error {
	sourceDigest, err := hex.DecodeString(tokenHMAC)
	if !s.SharesEnabled() || !objectid.Valid(linkID) || !collaborationRole(role) || err != nil || len(sourceDigest) != sha256.Size {
		return ErrInvalid
	}
	if dryRun {
		var exists bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM syntrofic_tex.project_sharing_links WHERE id=$1)`, linkID).Scan(&exists)
		if err == nil && exists {
			return errors.New("source reusable sharing link conflicts with a target link")
		}
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_sharing_links (project_id,id,role,imported_token_digest)
		VALUES ($1,$2,$3,$4)`, projectID, linkID, role, s.importedLinkDigest(projectID, sourceDigest))
	return err
}

type linkValidation struct {
	Valid       bool   `json:"valid"`
	Redirect    bool   `json:"redirect,omitempty"`
	ProjectName string `json:"projectName,omitempty"`
}

func (s *Service) loadSharingLink(ctx context.Context, tx *sql.Tx, projectID string) (sharingLink, error) {
	if s.sharing.linkKey == nil {
		return sharingLink{}, ErrNotFound
	}
	var link sharingLink
	err := tx.QueryRowContext(ctx, `SELECT id, coalesce(role,''), imported_token_digest FROM syntrofic_tex.project_sharing_links
		WHERE project_id=$1`, projectID).Scan(&link.ID, &link.role, &link.imported)
	if err != nil {
		return sharingLink{}, notFound(err)
	}
	mac := hmac.New(sha256.New, s.sharing.linkKey)
	_, _ = mac.Write([]byte("syntrofic-tex:sharing-link:" + projectID + ":" + link.ID))
	link.Token = base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	link.Privileges = false
	if link.role != "" {
		link.Privileges = link.role
	}
	return link, nil
}

func (s *Service) setSharingLink(ctx context.Context, userID, projectID, role string) (sharingLink, error) {
	var link sharingLink
	var changed bool
	err := s.modify(ctx, userID, projectID, ownerRole, func(tx *sql.Tx) error {
		if s.sharing.linkKey == nil {
			return ErrNotFound
		}
		var previous sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT role FROM syntrofic_tex.project_sharing_links WHERE project_id=$1`, projectID).Scan(&previous)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		changed = previous.Valid && previous.String != role
		if changed {
			if err := revokeGuestLinks(ctx, tx, projectID, guestModern); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_sharing_links (project_id,id,role)
			VALUES ($1,$2,NULLIF($3,'')) ON CONFLICT (project_id) DO UPDATE SET role=EXCLUDED.role,
			imported_token_digest=CASE WHEN project_sharing_links.role IS NOT DISTINCT FROM EXCLUDED.role
				THEN project_sharing_links.imported_token_digest ELSE NULL END`, projectID, id(), role)
		if err != nil {
			return err
		}
		link, err = s.loadSharingLink(ctx, tx, projectID)
		return err
	})
	if err == nil && changed {
		s.publishMembership(projectID, MembershipChange{GuestsChanged: true})
	}
	return link, err
}

func (s *Service) validateSharingLink(ctx context.Context, userID, projectID, token string) (linkValidation, error) {
	if !objectid.Valid(projectID) || !validSharingToken(token) {
		return linkValidation{}, nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return linkValidation{}, err
	}
	defer tx.Rollback()
	var legacyEnabled bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM syntrofic_tex.project_legacy_links WHERE project_id=$1 AND enabled)`, projectID).Scan(&legacyEnabled); err != nil {
		return linkValidation{}, err
	}
	if legacyEnabled {
		return linkValidation{}, nil
	}
	link, err := s.loadSharingLink(ctx, tx, projectID)
	if errors.Is(err, ErrNotFound) {
		return linkValidation{}, nil
	}
	if err != nil {
		return linkValidation{}, err
	}
	if !s.matchesSharingToken(projectID, link, token) {
		return linkValidation{}, nil
	}
	var role, name string
	var isLegacy bool
	err = tx.QueryRowContext(ctx, `SELECT p.name, coalesce(m.role,''),
		EXISTS (SELECT 1 FROM syntrofic_tex.project_legacy_members l WHERE l.project_id=p.id AND l.user_id=$2)
		FROM syntrofic_tex.projects p
		LEFT JOIN syntrofic_tex.project_members m ON m.project_id=p.id AND m.user_id=$2 WHERE p.id=$1 AND p.deleted_at IS NULL`, projectID, userID).Scan(&name, &role, &isLegacy)
	if errors.Is(err, sql.ErrNoRows) {
		return linkValidation{}, nil
	}
	if err != nil {
		return linkValidation{}, err
	}
	if !isLegacy && role != "" && roleRank(role) >= roleRank(link.role) {
		return linkValidation{Valid: true, Redirect: true}, tx.Commit()
	}
	if link.role == "" {
		return linkValidation{}, nil
	}
	return linkValidation{Valid: true, ProjectName: name}, tx.Commit()
}

// SharesEnabled reports whether this instance has a reusable link key.
func (s *Service) SharesEnabled() bool { return s.sharing.linkKey != nil }
