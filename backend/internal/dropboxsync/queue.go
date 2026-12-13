package dropboxsync

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/gitbridge"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func enqueueUser(ctx context.Context, db postgres.DBTX, userID string) error {
	_, err := db.ExecContext(ctx, `
		UPDATE syntrofic_tex.dropbox_jobs
		   SET generation=generation+1,pending=true,failed=false,next_run=now()
		 WHERE user_id=$1`, userID)
	return err
}

func (s *Service) scanChanges(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `
		SELECT user_id FROM syntrofic_tex.dropbox_jobs
		 WHERE NOT pending AND NOT failed AND running_until IS NULL`)
	if err != nil {
		return err
	}
	var idleUsers []string
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			_ = rows.Close()
			return err
		}
		idleUsers = append(idleUsers, uid)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(idleUsers) == 0 {
		return nil
	}

	var dirtyUsers []string
	for _, uid := range idleUsers {
		revs, err := s.projects.ListSyncableProjectRevisions(ctx, s.db, uid)
		if err != nil {
			return err
		}
		if len(revs) == 0 {
			continue
		}
		synced, err := s.dropboxProjectRevisions(ctx, uid)
		if err != nil {
			return err
		}
		for projID, rev := range revs {
			if syncedRev, ok := synced[projID]; !ok || syncedRev < rev {
				dirtyUsers = append(dirtyUsers, uid)
				break
			}
		}
	}
	if len(dirtyUsers) == 0 {
		return nil
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE syntrofic_tex.dropbox_jobs
		   SET pending=true, next_run=now(), generation=generation+1
		 WHERE user_id = ANY($1::text[])
		   AND NOT pending AND NOT failed AND running_until IS NULL`, dirtyUsers)
	return err
}

func (s *Service) dropboxProjectRevisions(ctx context.Context, userID string) (map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT project_id, revision FROM syntrofic_tex.dropbox_projects WHERE user_id = $1`, userID)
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

// Run performs durable work across server restarts. The row lock claims a job,
// while its lease lets a later process retry a job interrupted by a restart.
func (s *Service) Run(ctx context.Context) {
	poll := time.NewTicker(time.Second)
	scan := time.NewTicker(15 * time.Second)
	defer poll.Stop()
	defer scan.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-scan.C:
			if err := s.scanChanges(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("Dropbox project queue unavailable")
			}
		case <-poll.C:
			if err := s.runOne(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("Dropbox synchronization job failed")
			}
		}
	}
}

func (s *Service) runOne(ctx context.Context) error {
	lease := nonce()
	var userID string
	var generation int64
	err := s.db.QueryRowContext(ctx, `
		WITH candidate AS (
			SELECT user_id FROM syntrofic_tex.dropbox_jobs
			 WHERE (running_until IS NULL AND pending AND next_run<=now()) OR running_until<=now()
			 ORDER BY next_run,user_id LIMIT 1 FOR UPDATE SKIP LOCKED
		)
		UPDATE syntrofic_tex.dropbox_jobs j SET running_until=now()+interval '4 minutes',running_token=$1,pending=false,failed=false
		  FROM candidate c WHERE c.user_id=j.user_id
		RETURNING j.user_id,j.generation`, lease).Scan(&userID, &generation)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	job, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	err = func() (syncErr error) {
		defer func() {
			if recovered := recover(); recovered != nil {
				slog.Error("Dropbox synchronization job panicked", "user", userID, "panic", recovered)
				syncErr = errRemote
			}
		}()
		return s.syncAccount(job, userID)
	}()
	finished, finish := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer finish()
	retry, permanent, revoked := classifySyncError(err)
	if revoked {
		if unlinkErr := s.unlink(finished, userID); unlinkErr != nil {
			err = errors.Join(err, unlinkErr)
		} else {
			_ = s.setFlash(finished, userID, "dropbox_unlinked_error", "", false)
			if s.projects != nil {
				_ = s.projects.CreateNotification(finished, userID, "dropbox-unlinked", "dropbox_unlinked_error", nil)
			}
		}
		return err
	}
	if errors.Is(err, errFilesConflict) && s.projects != nil {
		_ = s.projects.CreateNotification(finished, userID, "dropbox-files-conflict", "dropbox_files_conflict", nil)
	}
	_, stateErr := s.db.ExecContext(finished, `
		UPDATE syntrofic_tex.dropbox_jobs SET running_until=NULL,running_token=NULL,
		 next_run=CASE WHEN generation<>$2 THEN now() ELSE now()+interval '1 minute' END,
		 pending=(generation<>$2 OR $3),failed=(generation=$2 AND $4)
		 WHERE user_id=$1 AND running_token=$5`, userID, generation, retry, permanent, lease)
	return errors.Join(err, stateErr)
}

func classifySyncError(err error) (retry, permanent, revoked bool) {
	switch {
	case err == nil:
		return false, false, false
	case isAuthRevoked(err):
		return false, false, true
	case errors.Is(err, errUnlinked), errors.Is(err, projects.ErrForbidden):
		return false, false, false
	case errors.Is(err, gitbridge.ErrConflict):
		return true, false, false
	case errors.Is(err, errFilesConflict),
		errors.Is(err, projects.ErrInvalid),
		errors.Is(err, projects.ErrLimit),
		errors.Is(err, projects.ErrUploadTooLarge),
		errors.Is(err, gitbridge.ErrInvalid),
		errors.Is(err, errLimit):
		return false, true, false
	default:
		return true, true, false
	}
}
