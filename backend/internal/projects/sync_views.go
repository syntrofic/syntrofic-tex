package projects

import (
	"context"
	"database/sql"
	"errors"

	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

// SyncableProject is a project eligible for bi-directional external synchronization.
type SyncableProject struct {
	ID       string
	Name     string
	Role     string
	Revision int64
}

const syncableMembershipPredicate = `m.role IN ('owner','readAndWrite','readOnly','review')
	AND syntrofic_tex.project_membership_active(m.project_id,m.user_id)
	AND NOT EXISTS (SELECT 1 FROM syntrofic_tex.project_guest_grants g WHERE g.project_id=m.project_id AND g.user_id=m.user_id)
	AND (m.role IN ('owner','readAndWrite') OR NOT EXISTS (
		SELECT 1 FROM syntrofic_tex.project_legacy_members l WHERE l.project_id=m.project_id AND l.user_id=m.user_id))`

// SyncableProject returns projectID metadata if userID is allowed to synchronize it.
func (s *Service) SyncableProject(ctx context.Context, q postgres.DBTX, userID, projectID string) (SyncableProject, error) {
	if q == nil {
		q = s.db
	}
	var result SyncableProject
	err := q.QueryRowContext(ctx, `
		SELECT p.id, p.name, m.role, p.revision
		  FROM syntrofic_tex.projects p
		  JOIN syntrofic_tex.project_members m ON p.id = m.project_id
		 WHERE p.id = $1 AND m.user_id = $2 AND `+syncableMembershipPredicate, projectID, userID).
		Scan(&result.ID, &result.Name, &result.Role, &result.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return result, ErrNotFound
	}
	return result, err
}

// ListSyncableProjects lists all non-archived, non-trashed projects syncable by userID.
func (s *Service) ListSyncableProjects(ctx context.Context, q postgres.DBTX, userID string) ([]SyncableProject, error) {
	if q == nil {
		q = s.db
	}
	rows, err := q.QueryContext(ctx, `
		SELECT p.id, p.name, m.role, p.revision
		  FROM syntrofic_tex.projects p
		  JOIN syntrofic_tex.project_members m ON p.id = m.project_id
		 WHERE m.user_id = $1 AND NOT m.archived AND NOT m.trashed
		   AND `+syncableMembershipPredicate+`
		 ORDER BY p.id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []SyncableProject
	for rows.Next() {
		var entry SyncableProject
		if err := rows.Scan(&entry.ID, &entry.Name, &entry.Role, &entry.Revision); err != nil {
			return nil, err
		}
		result = append(result, entry)
	}
	return result, rows.Err()
}

// DuplicateWritableProjectNames returns case-insensitive duplicate names among writable projects.
func (s *Service) DuplicateWritableProjectNames(ctx context.Context, q postgres.DBTX, userID string) ([]string, error) {
	if q == nil {
		q = s.db
	}
	rows, err := q.QueryContext(ctx, `
		SELECT min(p.name)
		  FROM syntrofic_tex.projects p
		  JOIN syntrofic_tex.project_members m ON p.id = m.project_id
		 WHERE m.user_id = $1 AND m.role IN ('owner','readAndWrite')
		   AND `+syncableMembershipPredicate+`
		 GROUP BY lower(p.name)
		HAVING count(*) > 1
		 ORDER BY min(p.name)`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// ListSyncableProjectRevisions maps active non-archived, non-trashed syncable project IDs to revisions.
func (s *Service) ListSyncableProjectRevisions(ctx context.Context, q postgres.DBTX, userID string) (map[string]int64, error) {
	if q == nil {
		q = s.db
	}
	rows, err := q.QueryContext(ctx, `
		SELECT p.id, p.revision
		  FROM syntrofic_tex.project_members m
		  JOIN syntrofic_tex.projects p ON p.id = m.project_id
		 WHERE m.user_id = $1 AND NOT m.archived AND NOT m.trashed
		   AND `+syncableMembershipPredicate, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	revs := make(map[string]int64)
	for rows.Next() {
		var id string
		var rev int64
		if err := rows.Scan(&id, &rev); err != nil {
			return nil, err
		}
		revs[id] = rev
	}
	return revs, rows.Err()
}

// TrashWritableMemberTx marks userID's writable membership row as trashed inside tx.
func (s *Service) TrashWritableMemberTx(ctx context.Context, tx *sql.Tx, projectID, userID string) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE syntrofic_tex.project_members SET trashed = true, archived = false
		 WHERE project_id = $1 AND user_id = $2 AND role IN ('owner','readAndWrite')`,
		projectID, userID)
	return err
}
