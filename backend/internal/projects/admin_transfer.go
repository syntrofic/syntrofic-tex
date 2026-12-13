package projects

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"github.com/syntrofic/syntrofic-tex/backend/internal/objectid"
	"slices"
	"strings"
)

// AdminTransferAllProjects transfers every non-deleted project owned by fromUserID
// to an active (non-suspended) user toUserID, adding a "transferred-from-<email>"
// tag on each transferred project for the recipient.
func (s *Service) AdminTransferAllProjects(
	ctx context.Context,
	fromUserID, toUserID string,
	audit func(*sql.Tx, []string) error,
) (int, error) {
	if !objectid.Valid(fromUserID) || !objectid.Valid(toUserID) || fromUserID == toUserID {
		return 0, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	accounts, err := lockTransferAccounts(ctx, tx, fromUserID, toUserID)
	if err != nil {
		return 0, err
	}
	if accounts[toUserID].suspended {
		return 0, ErrForbidden
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT id FROM syntrofic_tex.projects
		 WHERE owner_id = $1 AND deleted_at IS NULL
		 ORDER BY id FOR UPDATE`, fromUserID)
	if err != nil {
		return 0, err
	}
	var projectIDs []string
	for rows.Next() {
		var projectID string
		if err := rows.Scan(&projectID); err != nil {
			_ = rows.Close()
			return 0, err
		}
		projectIDs = append(projectIDs, projectID)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()

	if len(projectIDs) > 0 {
		tagName := "transferred-from-" + accounts[fromUserID].email
		if strings.TrimSpace(accounts[fromUserID].email) == "" {
			tagName = "transferred-from-" + fromUserID
		}
		tagName = truncateUTF16(tagName, 50)
		var tagID string
		err := tx.QueryRowContext(ctx, `
			INSERT INTO syntrofic_tex.project_tags (id, user_id, name)
			VALUES ($1, $2, $3)
			ON CONFLICT (user_id, name) DO UPDATE SET name = EXCLUDED.name
			RETURNING id`, id(), toUserID, tagName).Scan(&tagID)
		if err != nil {
			return 0, err
		}
		for _, projectID := range projectIDs {
			if err := reassignProjectOwner(ctx, tx, projectID, fromUserID, toUserID); err != nil {
				return 0, err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO syntrofic_tex.project_tag_members (user_id, tag_id, project_id)
				VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, toUserID, tagID, projectID); err != nil {
				return 0, err
			}
		}
	}

	if audit != nil {
		if err := audit(tx, projectIDs); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	for _, projectID := range projectIDs {
		s.publishMembership(projectID, MembershipChange{
			Members: true, Invites: true, AccessRequests: true,
			ReconnectUsers: []string{fromUserID, toUserID},
		})
	}
	return len(projectIDs), nil
}

// AdminTransferProject transfers a single non-deleted project to an active user.
func (s *Service) AdminTransferProject(
	ctx context.Context,
	projectID, toUserID string,
	audit func(*sql.Tx, string) error,
) error {
	if !objectid.Valid(projectID) || !objectid.Valid(toUserID) {
		return ErrInvalid
	}
	defer s.lockTree(projectID)()

	var previousOwner string
	if err := s.db.QueryRowContext(ctx, `
		SELECT owner_id FROM syntrofic_tex.projects
		 WHERE id = $1 AND deleted_at IS NULL`, projectID).Scan(&previousOwner); err != nil {
		return notFound(err)
	}
	if previousOwner == toUserID {
		return ErrInvalid
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Lock users before projects to match AdminTransferAllProjects and prevent AB-BA deadlocks.
	accounts, err := lockTransferAccounts(ctx, tx, previousOwner, toUserID)
	if err != nil {
		return err
	}
	if accounts[toUserID].suspended {
		return ErrForbidden
	}
	var currentOwner string
	err = tx.QueryRowContext(ctx, `
		SELECT owner_id FROM syntrofic_tex.projects
		 WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`, projectID).Scan(&currentOwner)
	if err != nil {
		return notFound(err)
	}
	if currentOwner != previousOwner {
		return ErrConflict
	}
	if err := reassignProjectOwner(ctx, tx, projectID, previousOwner, toUserID); err != nil {
		return err
	}
	if audit != nil {
		if err := audit(tx, previousOwner); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.publishMembership(projectID, MembershipChange{
		Members: true, Invites: true, AccessRequests: true,
		ReconnectUsers: []string{previousOwner, toUserID},
	})
	return nil
}

// AdminDownloadZip exports a non-deleted project archive for site administrators
// when unrestricted project administration is enabled.
func (s *Service) AdminDownloadZip(ctx context.Context, projectID string) (string, []byte, error) {
	if !objectid.Valid(projectID) {
		return "", nil, ErrNotFound
	}
	var ownerID string
	err := s.db.QueryRowContext(ctx, `
		SELECT owner_id FROM syntrofic_tex.projects
		 WHERE id = $1 AND deleted_at IS NULL`, projectID).Scan(&ownerID)
	if err != nil {
		return "", nil, notFound(err)
	}
	snapshot, err := s.Snapshot(ctx, ownerID, projectID)
	if err != nil {
		return "", nil, err
	}
	var archive bytes.Buffer
	if err := s.writeProjectZIP(ctx, &archive, snapshot); err != nil {
		return "", nil, err
	}
	return strings.TrimSpace(snapshot.Name) + ".zip", archive.Bytes(), nil
}

type transferAccount struct {
	email     string
	suspended bool
}

func lockTransferAccounts(ctx context.Context, tx *sql.Tx, a, b string) (map[string]transferAccount, error) {
	ids := []string{a, b}
	slices.Sort(ids)
	accounts := make(map[string]transferAccount, 2)
	for _, userID := range ids {
		var acct transferAccount
		err := tx.QueryRowContext(ctx, `
			SELECT email, suspended FROM syntrofic_tex.users
			 WHERE id = $1 AND issuer <> $2 FOR UPDATE`, userID, guestIssuer).Scan(&acct.email, &acct.suspended)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		accounts[userID] = acct
	}
	return accounts, nil
}

func reassignProjectOwner(ctx context.Context, tx *sql.Tx, projectID, fromUserID, toUserID string) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE syntrofic_tex.project_members SET role = 'readAndWrite'
		 WHERE project_id = $1 AND user_id = $2`, projectID, fromUserID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_members (project_id, user_id, role, archived, trashed)
		VALUES ($1, $2, 'owner', false, false)
		ON CONFLICT (project_id, user_id) DO UPDATE SET role = 'owner', archived = false, trashed = false`,
		projectID, toUserID); err != nil {
		return err
	}
	if _, err := makeLegacyMemberDirect(ctx, tx, projectID, toUserID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM syntrofic_tex.project_guest_grants
		 WHERE project_id = $1 AND user_id = $2`, projectID, toUserID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM syntrofic_tex.project_invites i USING syntrofic_tex.users u
		 WHERE i.project_id = $1 AND u.id = $2 AND u.email_verified AND i.email = lower(u.email)`, projectID, toUserID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM syntrofic_tex.project_access_requests
		 WHERE project_id = $1 AND user_id = $2`, projectID, toUserID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE syntrofic_tex.projects SET owner_id = $2 WHERE id = $1`, projectID, toUserID)
	return err
}

func truncateUTF16(value string, maxUnits int) string {
	units := 0
	for idx, r := range value {
		width := 1
		if r > 0xffff {
			width = 2
		}
		if units+width > maxUnits {
			return value[:idx]
		}
		units += width
	}
	return value
}
