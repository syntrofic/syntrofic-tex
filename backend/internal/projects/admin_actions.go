package projects

import (
	"context"
	"database/sql"
	"errors"
	"github.com/syntrofic/syntrofic-tex/backend/internal/objectid"
	"net/url"
	"strings"
)

// AdminProjectIDFromLink resolves the original public link formats for an already
// authorized administrator. It can find retained tombstones without granting access.
func (s *Service) AdminProjectIDFromLink(ctx context.Context, search string) (string, error) {
	if !s.SharesEnabled() || search == "" {
		return "", nil
	}
	token := search
	if address, err := url.Parse(search); err == nil && strings.HasPrefix(address.Path, "/") {
		token = strings.TrimPrefix(address.Path, "/")
		token = strings.TrimPrefix(token, "read/")
	}
	var projectID string
	var err error
	switch {
	case ValidLegacyShareToken(token, true):
		err = s.db.QueryRowContext(ctx, `
			SELECT l.project_id FROM syntrofic_tex.project_legacy_links l
			JOIN syntrofic_tex.projects p ON p.id=l.project_id
			WHERE l.read_digest=$1 AND (l.enabled OR p.deleted_at IS NOT NULL)`, s.legacyDigest("read", token)).Scan(&projectID)
	case ValidLegacyShareToken(token, false):
		err = s.db.QueryRowContext(ctx, `
			SELECT l.project_id FROM syntrofic_tex.project_legacy_links l
			JOIN syntrofic_tex.projects p ON p.id=l.project_id
			WHERE l.edit_digest=$1 AND (l.enabled OR p.deleted_at IS NOT NULL)`, s.legacyDigest("edit", token)).Scan(&projectID)
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return projectID, err
}

// AdminSetProjectDeleted changes the state of a project after the caller has
// verified its administrator. Its audit callback shares the project transaction.
func (s *Service) AdminSetProjectDeleted(ctx context.Context, actorID, projectID string, deleted bool, audit func(*sql.Tx) error) (string, error) {
	if !objectid.Valid(projectID) || !objectid.Valid(actorID) || audit == nil {
		return "", ErrInvalid
	}
	defer s.lockTree(projectID)()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var name, owner string
	err = tx.QueryRowContext(ctx, `SELECT name,owner_id FROM syntrofic_tex.projects
		WHERE id=$1 AND (deleted_at IS NULL)=$2 FOR UPDATE`, projectID, deleted).Scan(&name, &owner)
	if err != nil {
		return "", notFound(err)
	}
	if deleted {
		err = s.tombstoneProject(ctx, tx, actorID, projectID)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE syntrofic_tex.projects SET deleted_at=NULL,deleted_by=NULL WHERE id=$1`, projectID)
		if err == nil {
			_, err = tx.ExecContext(ctx, `UPDATE syntrofic_tex.project_members SET trashed=false WHERE project_id=$1 AND user_id=$2`, projectID, owner)
		}
	}
	if err != nil {
		return "", err
	}
	if err := audit(tx); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	if deleted {
		s.publishMembership(projectID, MembershipChange{Deleted: true})
	}
	return name, nil
}
