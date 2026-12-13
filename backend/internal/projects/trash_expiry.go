package projects

import (
	"context"
	"database/sql"
	"errors"
	"github.com/syntrofic/syntrofic-tex/backend/internal/objectid"
	"log/slog"
	"time"
)

const (
	trashMaintenanceInterval = 15 * time.Minute
	trashMaintenanceBatch    = 100
)

// AdminPurgeProject irreversibly removes an existing tombstone after the
// caller has authorized the site administrator. Its audit shares the transaction.
func (s *Service) AdminPurgeProject(ctx context.Context, projectID string, audit func(*sql.Tx, string) error) error {
	if audit == nil {
		return ErrForbidden
	}
	if !objectid.Valid(projectID) {
		return ErrNotFound
	}
	return s.purgeProject(ctx, projectID, nil, audit)
}

func (s *Service) purgeProject(ctx context.Context, projectID string, before *time.Time, audit func(*sql.Tx, string) error) error {
	defer s.lockTree(projectID)()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var name string
	err = tx.QueryRowContext(ctx, `SELECT name FROM syntrofic_tex.projects
		WHERE id=$1 AND deleted_at IS NOT NULL AND ($2::timestamptz IS NULL OR deleted_at<$2)
		FOR UPDATE`, projectID, before).Scan(&name)
	if err != nil {
		return notFound(err)
	}
	if audit != nil {
		if err := audit(tx, name); err != nil {
			return err
		}
	}
	// Retirements survive cascades and process restarts. Deduplication lets two
	// purged copies of the same image share a single retirement.
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_image_retirements(object_id)
		SELECT image_object_id FROM syntrofic_tex.project_attachments WHERE project_id=$1 AND image_object_id IS NOT NULL
		UNION
		SELECT image_object_id FROM syntrofic_tex.history_entries WHERE project_id=$1 AND image_object_id IS NOT NULL
		ON CONFLICT DO NOTHING`, projectID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.admin_audit_entries WHERE target_type='project' AND target_id=$1`, projectID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.projects WHERE id=$1`, projectID); err != nil {
		return err
	}
	return tx.Commit()
}

// ExpireDeletedProjects purges a bounded batch of tombstones older than before.
// A concurrent restore or prior purge removes a project from this batch.
func (s *Service) ExpireDeletedProjects(ctx context.Context, before time.Time) (int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM syntrofic_tex.projects
		WHERE deleted_at<$1 ORDER BY deleted_at,id LIMIT $2`, before, trashMaintenanceBatch)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	var expired int
	var failures error
	for _, id := range ids {
		err := s.purgeProject(ctx, id, &before, nil)
		switch {
		case errors.Is(err, ErrNotFound):
		case err != nil:
			failures = errors.Join(failures, err)
		default:
			expired++
		}
		if ctx.Err() != nil {
			break
		}
	}
	return expired, failures
}

// RunTrashMaintenance expires old tombstones when retention is configured and
// drains private image retirements even when automatic expiration is disabled.
func (s *Service) RunTrashMaintenance(ctx context.Context, retention time.Duration, logger *slog.Logger) {
	if retention <= 0 && s.images == nil {
		return
	}
	ticker := time.NewTicker(trashMaintenanceInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if retention > 0 {
			if _, err := s.ExpireDeletedProjects(ctx, time.Now().Add(-retention)); err != nil && ctx.Err() == nil {
				logger.ErrorContext(ctx, "expire deleted projects", "error", err)
			}
		}
		if err := s.drainRetiredProjectImages(ctx); err != nil && ctx.Err() == nil {
			logger.WarnContext(ctx, "retire purged project images", "error", err)
		}
		if err := s.DrainOrphanBlobs(ctx); err != nil && ctx.Err() == nil {
			logger.WarnContext(ctx, "drain orphan CAS blobs", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) DrainOrphanBlobs(ctx context.Context) error {
	if s.images == nil || s.db == nil {
		return nil
	}
	var failures error
	for range trashMaintenanceBatch {
		processed, err := s.gcOneOrphanBlob(ctx)
		if err != nil {
			failures = errors.Join(failures, err)
		}
		if !processed || ctx.Err() != nil {
			break
		}
	}
	return failures
}

func (s *Service) gcOneOrphanBlob(ctx context.Context) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var digest string
	err = tx.QueryRowContext(ctx, `
		SELECT sha256 FROM syntrofic_tex.blobs
		 WHERE touched_at < CURRENT_TIMESTAMP - interval '15 minutes'
		 ORDER BY touched_at, sha256 LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&digest)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	inUse, err := isBlobReferenced(ctx, tx, digest)
	if err != nil {
		return false, err
	}
	if inUse {
		if _, err := tx.ExecContext(ctx, `UPDATE syntrofic_tex.blobs SET touched_at = CURRENT_TIMESTAMP WHERE sha256 = $1`, digest); err != nil {
			return false, err
		}
		return true, tx.Commit()
	}
	if err := s.images.Remove(ctx, digest); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.blobs WHERE sha256 = $1`, digest); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func (s *Service) drainRetiredProjectImages(ctx context.Context) error {
	if s.images == nil {
		return nil
	}
	var failures error
	for range trashMaintenanceBatch {
		retired, err := s.retireProjectImage(ctx)
		if err != nil {
			failures = errors.Join(failures, err)
		}
		if !retired || ctx.Err() != nil {
			break
		}
	}
	return failures
}

func (s *Service) retireProjectImage(ctx context.Context) (bool, error) {
	return s.retireQueuedImage(ctx, "")
}

func (s *Service) retireQueuedImage(ctx context.Context, targetID string) (bool, error) {
	if s.images == nil {
		return false, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var id string
	if targetID != "" {
		err = tx.QueryRowContext(ctx, `
			SELECT object_id FROM syntrofic_tex.project_image_retirements
			 WHERE object_id = $1 FOR UPDATE SKIP LOCKED`, targetID).Scan(&id)
	} else {
		err = tx.QueryRowContext(ctx, `
			SELECT object_id FROM syntrofic_tex.project_image_retirements
			 WHERE next_attempt_at <= CURRENT_TIMESTAMP
			 ORDER BY next_attempt_at,object_id LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&id)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	inUse, err := isBlobReferenced(ctx, tx, id)
	if err != nil {
		return false, err
	}
	if !inUse {
		if err := s.images.Remove(ctx, id); err != nil {
			_, retryErr := tx.ExecContext(ctx, `UPDATE syntrofic_tex.project_image_retirements
				SET next_attempt_at=CURRENT_TIMESTAMP+interval '15 minutes' WHERE object_id=$1`, id)
			if retryErr == nil {
				retryErr = tx.Commit()
			}
			return retryErr == nil, errors.Join(err, retryErr)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.blobs WHERE sha256 = $1`, id); err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_image_retirements WHERE object_id=$1`, id); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
