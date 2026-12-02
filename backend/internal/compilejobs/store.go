package compilejobs

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/riverqueue/river"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

var (
	errBusy            = errors.New("compile already active for this user and project")
	errLargeInput      = errors.New("compile input exceeds the allowed size")
	errInvalidInput    = errors.New("invalid compile input")
	errInvalidMainFile = errors.New("invalid main file")
)

type build struct {
	ID         string
	UserID     string
	Status     string
	Revision   int64
	StartedAt  sql.NullTime
	FinishedAt sql.NullTime
}

func (b build) active() bool { return b.Status == statusQueued || b.Status == statusRunning }

func (s *Service) submit(ctx context.Context, userID string, input Input, allowCache bool) (string, error) {
	input.Snapshot.Files = slices.Clone(input.Snapshot.Files)
	for i := range input.Snapshot.Files {
		file := &input.Snapshot.Files[i]
		if file.Image != nil {
			file.Content = nil
		}
	}
	data, err := json.Marshal(input)
	if err != nil {
		return "", err
	}
	// Bump the cache version if the bundled engine or output semantics change.
	cacheKey := previewKey(data)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	projectID := input.Snapshot.ProjectID
	if err := lockMembership(ctx, tx, userID, projectID); err != nil {
		return "", err
	}
	if allowCache {
		var id string
		err := tx.QueryRowContext(ctx, `
			SELECT id FROM syntrofic_tex.compile_builds
			WHERE project_id = $1 AND user_id = $2 AND cache_key = $3 AND status = 'success'
			ORDER BY finished_at DESC LIMIT 1`, projectID, userID, cacheKey).Scan(&id)
		if err == nil {
			return id, tx.Commit()
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}
	// Close a stranded build before checking the active-build constraint. River
	// records terminal state even if a worker dies before publishing a result.
	if _, err := tx.ExecContext(ctx, `
		UPDATE syntrofic_tex.compile_builds b SET
			status = CASE WHEN r.state = 'cancelled' THEN 'terminated' ELSE 'error' END,
			finished_at = CURRENT_TIMESTAMP
		FROM syntrofic_tex.river_job r
		WHERE b.project_id = $1 AND b.user_id = $2 AND b.status IN ('queued', 'running')
		  AND r.id = b.river_job_id AND r.state IN ('completed', 'discarded', 'cancelled')`, projectID, userID); err != nil {
		return "", err
	}
	var random [12]byte
	rand.Read(random[:])
	buildID := hex.EncodeToString(random[:])
	var id string
	err = tx.QueryRowContext(ctx, `
		INSERT INTO syntrofic_tex.compile_builds (id, project_id, user_id, revision, input, cache_key, status)
		VALUES ($1, $2, $3, $4, $5, $6, 'queued')
		ON CONFLICT (project_id, user_id) WHERE status IN ('queued', 'running') DO NOTHING
		RETURNING id`, buildID, projectID, userID, input.Snapshot.Revision, data, cacheKey).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errBusy
	}
	if err != nil {
		return "", err
	}
	job, err := s.queue.InsertTx(ctx, tx, compileArgs{BuildID: id}, &river.InsertOpts{Queue: queueName, MaxAttempts: 3})
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE syntrofic_tex.compile_builds SET river_job_id = $1 WHERE id = $2`, job.Job.ID, id); err != nil {
		return "", err
	}
	return id, tx.Commit()
}

func previewKey(input []byte) string {
	hash := sha256.New()
	hash.Write([]byte("texlive-2026.1-sandbox-v1\x00"))
	hash.Write(input)
	return hex.EncodeToString(hash.Sum(nil))
}

func (s *Service) clearPreview(ctx context.Context, userID, projectID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockMembership(ctx, tx, userID, projectID); err != nil {
		return err
	}
	// The preview may still be open in another tab. Drop reuse eligibility
	// while leaving old build identifiers and their authorized downloads valid.
	if _, err := tx.ExecContext(ctx, `
		UPDATE syntrofic_tex.compile_builds SET cache_key = NULL
		WHERE project_id = $1 AND user_id = $2 AND cache_key IS NOT NULL`, projectID, userID); err != nil {
		return err
	}
	return tx.Commit()
}

func lockMembership(ctx context.Context, tx *sql.Tx, userID, projectID string) error {
	var role string
	err := tx.QueryRowContext(ctx, `
		SELECT role FROM syntrofic_tex.project_members
		WHERE project_id = $1 AND user_id = $2
		AND syntrofic_tex.project_membership_active(project_id,user_id) FOR SHARE`, projectID, userID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return projects.ErrForbidden
	}
	return err
}

func (s *Service) get(ctx context.Context, userID, projectID, buildID string) (build, error) {
	var current build
	err := s.db.QueryRowContext(ctx, `
		SELECT b.id, b.user_id, CASE
			WHEN b.status IN ('queued', 'running') AND r.state = 'cancelled' THEN 'terminated'
			WHEN b.status IN ('queued', 'running') AND r.state IN ('completed', 'discarded') THEN 'error'
			ELSE b.status END,
			b.revision, b.started_at, coalesce(b.finished_at, r.finalized_at)
		FROM syntrofic_tex.compile_builds b
		JOIN syntrofic_tex.project_members m ON m.project_id = b.project_id AND m.user_id = $3
		    AND syntrofic_tex.project_membership_active(m.project_id,m.user_id)
		LEFT JOIN syntrofic_tex.river_job r ON r.id = b.river_job_id
		WHERE b.id = $1 AND b.project_id = $2`, buildID, projectID, userID).Scan(
		&current.ID, &current.UserID, &current.Status, &current.Revision, &current.StartedAt, &current.FinishedAt)
	return current, err
}

func (s *Service) wait(ctx context.Context, userID, projectID, buildID string) (build, error) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		current, err := s.get(ctx, userID, projectID, buildID)
		if err != nil || !current.active() {
			return current, err
		}
		select {
		case <-ctx.Done():
			return build{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

func (s *Service) cancel(ctx context.Context, userID, projectID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockMembership(ctx, tx, userID, projectID); err != nil {
		return err
	}
	var jobID int64
	err = tx.QueryRowContext(ctx, `
		UPDATE syntrofic_tex.compile_builds SET status = 'terminated', finished_at = CURRENT_TIMESTAMP
		WHERE project_id = $1 AND user_id = $2 AND status IN ('queued', 'running')
		RETURNING river_job_id`, projectID, userID).Scan(&jobID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := s.queue.JobCancelTx(ctx, tx, jobID); err != nil && !errors.Is(err, river.ErrNotFound) {
		return err
	}
	return tx.Commit()
}

func (s *Service) claim(ctx context.Context, buildID string, attempt int) (Input, error) {
	var input Input
	var data []byte
	err := s.db.QueryRowContext(ctx, `
		UPDATE syntrofic_tex.compile_builds b SET status = 'running',
			attempt = $2, started_at = coalesce(started_at, CURRENT_TIMESTAMP)
		WHERE id = $1 AND status IN ('queued', 'running') AND attempt < $2
		  AND EXISTS (SELECT 1 FROM syntrofic_tex.project_members m WHERE m.project_id = b.project_id AND m.user_id = b.user_id
		      AND syntrofic_tex.project_membership_active(m.project_id,m.user_id))
		RETURNING input`, buildID, attempt).Scan(&data)
	if err != nil {
		return input, err
	}
	if err := json.Unmarshal(data, &input); err != nil {
		return Input{}, errors.New("invalid stored compile input")
	}
	// Older rows also kept their build identifier inside the captured JSON.
	if input.BuildID == "" {
		input.BuildID = buildID
	}
	return input, nil
}

func (s *Service) finish(ctx context.Context, buildID string, attempt int, result Result) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	changed, err := tx.ExecContext(ctx, `
		UPDATE syntrofic_tex.compile_builds SET status = $3, finished_at = CURRENT_TIMESTAMP
		WHERE id = $1 AND attempt = $2 AND status = 'running'`, buildID, attempt, result.Status)
	if err != nil {
		return err
	}
	updated, err := changed.RowsAffected()
	if err != nil || updated == 0 {
		return err
	}
	for name, content := range result.Files {
		hash := sha256.Sum256(content)
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO syntrofic_tex.compile_artifacts (build_id, name, content, sha256)
			VALUES ($1, $2, $3, $4)`, buildID, name, content, hex.EncodeToString(hash[:])); err != nil {
			return err
		}
	}
	return tx.Commit()
}
