package projects

import (
	"context"
	"database/sql"
	"errors"

	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

// ListProjectMemberIDs returns all user IDs holding membership rows on projectID.
func ListProjectMemberIDs(ctx context.Context, q postgres.DBTX, projectID string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT user_id FROM syntrofic_tex.project_members
		 WHERE project_id = $1
		 ORDER BY user_id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ListDirectMemberRoles returns direct non-guest, non-legacy member roles keyed by user ID.
func ListDirectMemberRoles(ctx context.Context, q postgres.DBTX, projectID string) (map[string]string, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT m.user_id, m.role
		  FROM syntrofic_tex.project_members m
		 WHERE m.project_id = $1
		   AND NOT EXISTS (
		       SELECT 1 FROM syntrofic_tex.project_legacy_members l
		        WHERE (l.project_id, l.user_id) = (m.project_id, m.user_id)
		   )`, projectID)
	if err != nil {
		return nil, err
	}
	raw := make(map[string]string)
	userIDs := make([]string, 0)
	for rows.Next() {
		var uid, role string
		if err := rows.Scan(&uid, &role); err != nil {
			_ = rows.Close()
			return nil, err
		}
		raw[uid] = role
		userIDs = append(userIDs, uid)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if len(userIDs) == 0 {
		return raw, nil
	}
	profiles, err := iam.LookupProfiles(ctx, q, userIDs)
	if err != nil {
		return nil, err
	}
	roles := make(map[string]string, len(raw))
	for uid, role := range raw {
		if p, ok := profiles[uid]; ok && p.Issuer != iam.GuestIssuer {
			roles[uid] = role
		}
	}
	return roles, nil
}

// LockDocEntryForWriteTx locks the project row then the doc entry row in canonical lock order.
// Returns ErrNotFound if either row is missing or entry is not a text doc.
func LockDocEntryForWriteTx(ctx context.Context, tx *sql.Tx, projectID, docID string) error {
	if !kernel.ValidObjectID(projectID) || !kernel.ValidObjectID(docID) {
		return ErrNotFound
	}
	var lockID string
	err := tx.QueryRowContext(ctx, `
		SELECT id FROM syntrofic_tex.projects WHERE id = $1 FOR UPDATE`, projectID).Scan(&lockID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	var kind string
	err = tx.QueryRowContext(ctx, `
		SELECT kind FROM syntrofic_tex.project_entries
		 WHERE project_id = $1 AND id = $2 FOR UPDATE`, projectID, docID).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && kind != "doc") {
		return ErrNotFound
	}
	return err
}

// ReadDocEntryMeta reads a text document's current version and body.
func ReadDocEntryMeta(ctx context.Context, q postgres.DBTX, projectID, docID string) (version int64, body string, err error) {
	err = q.QueryRowContext(ctx, `
		SELECT version, coalesce(body, '')
		  FROM syntrofic_tex.project_entries
		 WHERE project_id = $1 AND id = $2 AND kind = 'doc'`, projectID, docID).
		Scan(&version, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", ErrNotFound
	}
	return version, body, err
}

// WriteMaterializedDocTx updates a doc entry's materialized body/version and optionally advances project revision.
func WriteMaterializedDocTx(ctx context.Context, tx *sql.Tx, projectID, docID, body, actorID string, advanceProject bool) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE syntrofic_tex.project_entries SET body = $3, version = version + 1
		 WHERE project_id = $1 AND id = $2`, projectID, docID, body); err != nil {
		return err
	}
	if advanceProject {
		return BumpRevisionTx(ctx, tx, projectID, actorID)
	}
	return nil
}

// BumpRevisionTx increments the project's revision and last_updated metadata inside tx.
func BumpRevisionTx(ctx context.Context, tx *sql.Tx, projectID, actorID string) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE syntrofic_tex.projects
		   SET revision = revision + 1, last_updated = CURRENT_TIMESTAMP,
		       last_updated_by = NULLIF($2, '')
		 WHERE id = $1`, projectID, actorID)
	return err
}

// HasEntry reports whether entryID exists inside projectID.
func HasEntry(ctx context.Context, q postgres.DBTX, projectID, entryID string) (bool, error) {
	var exists bool
	err := q.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM syntrofic_tex.project_entries
			 WHERE project_id = $1 AND id = $2
		)`, projectID, entryID).Scan(&exists)
	return exists, err
}

// ListEntryIDs returns the set of entry IDs currently belonging to projectID.
func ListEntryIDs(ctx context.Context, q postgres.DBTX, projectID string) (map[string]bool, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id FROM syntrofic_tex.project_entries WHERE project_id = $1`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = true
	}
	return ids, rows.Err()
}

// ListDocEntryPaths maps text doc entry IDs in projectID to their project-relative paths.
func ListDocEntryPaths(ctx context.Context, q postgres.DBTX, projectID string) (map[string]string, error) {
	rows, err := q.QueryContext(ctx, `
		WITH RECURSIVE paths AS (
			SELECT id, kind, ''::text AS pathname
			  FROM syntrofic_tex.project_entries
			 WHERE project_id = $1 AND parent_id IS NULL
			UNION ALL
			SELECT e.id, e.kind, concat_ws('/', nullif(p.pathname, ''), e.name)
			  FROM syntrofic_tex.project_entries e
			  JOIN paths p ON p.id = e.parent_id
			 WHERE e.project_id = $1
		)
		SELECT id, pathname FROM paths WHERE kind = 'doc'`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	paths := make(map[string]string)
	for rows.Next() {
		var id, path string
		if err := rows.Scan(&id, &path); err != nil {
			return nil, err
		}
		paths[id] = path
	}
	return paths, rows.Err()
}
