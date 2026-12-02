package projects

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
)

type sharingLink struct {
	ID         string `json:"_id"`
	Token      string `json:"token"`
	Privileges any    `json:"privileges"`
	role       string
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
	err := tx.QueryRowContext(ctx, `SELECT id, coalesce(role,'') FROM syntrofic_tex.project_sharing_links
		WHERE project_id=$1`, projectID).Scan(&link.ID, &link.role)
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
			VALUES ($1,$2,NULLIF($3,'')) ON CONFLICT (project_id) DO UPDATE SET role=EXCLUDED.role`, projectID, id(), role)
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
	if !objectID.MatchString(projectID) || !validInviteToken(token) {
		return linkValidation{}, nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return linkValidation{}, err
	}
	defer tx.Rollback()
	link, err := s.loadSharingLink(ctx, tx, projectID)
	if errors.Is(err, ErrNotFound) {
		return linkValidation{}, nil
	}
	if err != nil {
		return linkValidation{}, err
	}
	if !hmac.Equal([]byte(link.Token), []byte(token)) {
		return linkValidation{}, nil
	}
	var role, name string
	err = tx.QueryRowContext(ctx, `SELECT p.name, coalesce(m.role,'') FROM syntrofic_tex.projects p
		LEFT JOIN syntrofic_tex.project_members m ON m.project_id=p.id AND m.user_id=$2 WHERE p.id=$1 AND p.deleted_at IS NULL`, projectID, userID).Scan(&name, &role)
	if errors.Is(err, sql.ErrNoRows) {
		return linkValidation{}, nil
	}
	if err != nil {
		return linkValidation{}, err
	}
	if role != "" && roleRank(role) >= roleRank(link.role) {
		return linkValidation{Valid: true, Redirect: true}, tx.Commit()
	}
	if link.role == "" {
		return linkValidation{}, nil
	}
	return linkValidation{Valid: true, ProjectName: name}, tx.Commit()
}

// SharesEnabled reports whether this instance has a reusable link key.
func (s *Service) SharesEnabled() bool { return s.sharing.linkKey != nil }
