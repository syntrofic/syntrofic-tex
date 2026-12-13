package dropboxsync

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/gitbridge"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type dbExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func enqueueUser(ctx context.Context, db dbExecutor, userID string) error {
	_, err := db.ExecContext(ctx, `
		UPDATE syntrofic_tex.dropbox_jobs
		   SET generation=generation+1,pending=true,failed=false,next_run=now()
		 WHERE user_id=$1`, userID)
	return err
}

type project struct {
	ID, Name, Role string
	Revision       int64
}

const allowedMembership = `m.role IN ('owner','readAndWrite','readOnly','review')
	AND syntrofic_tex.project_membership_active(m.project_id,m.user_id)
	AND NOT EXISTS (SELECT 1 FROM syntrofic_tex.project_guest_grants g WHERE g.project_id=m.project_id AND g.user_id=m.user_id)
	AND (m.role IN ('owner','readAndWrite') OR NOT EXISTS (
		SELECT 1 FROM syntrofic_tex.project_legacy_members l WHERE l.project_id=m.project_id AND l.user_id=m.user_id))`

func (s *Service) project(ctx context.Context, userID, projectID string) (project, error) {
	var result project
	err := s.db.QueryRowContext(ctx, `
		SELECT p.id,p.name,m.role,p.revision FROM syntrofic_tex.projects p
		JOIN syntrofic_tex.project_members m ON p.id=m.project_id
		WHERE p.id=$1 AND m.user_id=$2 AND `+allowedMembership, projectID, userID).
		Scan(&result.ID, &result.Name, &result.Role, &result.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return result, projects.ErrNotFound
	}
	return result, err
}

func (s *Service) projectList(ctx context.Context, userID string) ([]project, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT p.id,p.name,m.role,p.revision FROM syntrofic_tex.projects p
		JOIN syntrofic_tex.project_members m ON p.id=m.project_id
		WHERE m.user_id=$1 AND NOT m.archived AND NOT m.trashed AND `+allowedMembership+` ORDER BY p.id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []project
	for rows.Next() {
		var entry project
		if err := rows.Scan(&entry.ID, &entry.Name, &entry.Role, &entry.Revision); err != nil {
			return nil, err
		}
		result = append(result, entry)
	}
	return result, rows.Err()
}

func (s *Service) duplicateNames(ctx context.Context, userID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT min(p.name) FROM syntrofic_tex.projects p
		JOIN syntrofic_tex.project_members m ON p.id=m.project_id
		WHERE m.user_id=$1 AND m.role IN ('owner','readAndWrite') AND `+allowedMembership+`
		GROUP BY lower(p.name) HAVING count(*)>1 ORDER BY min(p.name)`, userID)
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

func (s *Service) scanChanges(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE syntrofic_tex.dropbox_jobs j SET pending=true, next_run=now(), generation=generation+1
		 WHERE NOT j.pending AND NOT j.failed AND j.running_until IS NULL AND EXISTS (
			SELECT 1 FROM syntrofic_tex.project_members m JOIN syntrofic_tex.projects p ON p.id=m.project_id
			LEFT JOIN syntrofic_tex.dropbox_projects d ON d.user_id=m.user_id AND d.project_id=p.id
			WHERE m.user_id=j.user_id AND NOT m.archived AND NOT m.trashed
			  AND `+allowedMembership+` AND (d.revision IS NULL OR d.revision<p.revision))`)
	return err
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
			if s.notify != nil {
				_ = s.notify(finished, userID, "dropbox-unlinked", "dropbox_unlinked_error", nil)
			}
		}
		return err
	}
	if errors.Is(err, errFilesConflict) && s.notify != nil {
		_ = s.notify(finished, userID, "dropbox-files-conflict", "dropbox_files_conflict", nil)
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
