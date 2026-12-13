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
	id, _, err := s.submitOrCoalesce(ctx, userID, input, allowCache, false)
	return id, err
}

func (s *Service) submitAndWait(ctx context.Context, userID string, input Input, allowCache bool) (build, error) {
	id, coalesced, err := s.submitOrCoalesce(ctx, userID, input, allowCache, allowCache)
	if err != nil {
		return build{}, err
	}
	waitCtx, cancel := context.WithTimeout(ctx, s.compileWaitTimeout(input))
	defer cancel()
	completed, err := s.wait(waitCtx, userID, input.Snapshot.ProjectID, id)
	if err != nil {
		return build{}, err
	}
	if !coalesced {
		return completed, nil
	}
	if ctx.Err() != nil {
		return build{}, ctx.Err()
	}
	ownID, _, err := s.submitOrCoalesce(ctx, userID, input, allowCache, false)
	if err != nil {
		return build{}, err
	}
	return s.wait(waitCtx, userID, input.Snapshot.ProjectID, ownID)
}

func (s *Service) submitOrCoalesce(ctx context.Context, userID string, input Input, allowCache, coalesce bool) (string, bool, error) {
	execution, ok := s.projects.CompileProfiles().Execution(input.Snapshot.ImageName, input.Snapshot.Compiler, input.Snapshot.Png2PDF && !input.Draft)
	if !ok {
		return "", false, errUnsupportedImage
	}
	input.Execution = execution
	input.TimeoutSeconds = input.Snapshot.CompileTimeoutSeconds
	if input.TimeoutSeconds <= 0 {
		input.TimeoutSeconds = s.projects.CompileProfiles().CompileTimeoutSeconds()
	}
	input.Snapshot.Files = slices.Clone(input.Snapshot.Files)
	for i := range input.Snapshot.Files {
		file := &input.Snapshot.Files[i]
		if file.Image != nil {
			file.Content = nil
		}
	}
	auxKey, err := auxiliaryKey(input)
	if err != nil {
		return "", false, err
	}
	data, err := json.Marshal(input)
	if err != nil {
		return "", false, err
	}
	cacheKey, err := previewKeyHash(input)
	if err != nil {
		return "", false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()
	projectID := input.Snapshot.ProjectID
	if err := lockMembership(ctx, tx, userID, projectID); err != nil {
		return "", false, err
	}
	// Serialize concurrent submissions for the same project revision so stampeding
	// collaborators see the first transaction's row and coalesce onto one build.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext($1), hashtext($2))`, projectID, cacheKey); err != nil {
		return "", false, err
	}
	if allowCache {
		var id string
		err := tx.QueryRowContext(ctx, `
			SELECT id FROM syntrofic_tex.compile_builds
			WHERE project_id = $1 AND user_id = $2 AND cache_key = $3 AND status = 'success'
			ORDER BY finished_at DESC LIMIT 1`, projectID, userID, cacheKey).Scan(&id)
		if err == nil {
			return id, false, tx.Commit()
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
		}
		var donorID string
		err = tx.QueryRowContext(ctx, `
			SELECT b.id FROM syntrofic_tex.compile_builds b
			WHERE b.project_id = $1 AND b.cache_key = $2 AND b.status = 'success'
			ORDER BY b.finished_at DESC LIMIT 1
			FOR SHARE SKIP LOCKED`, projectID, cacheKey).Scan(&donorID)
		if err == nil {
			clonedID, err := cloneCachedBuildTx(ctx, tx, donorID, projectID, userID, input.Snapshot.Revision, data, cacheKey, auxKey)
			if err != nil {
				return "", false, err
			}
			return clonedID, false, tx.Commit()
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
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
		return "", false, err
	}

	var activeID, activeStatus string
	err = tx.QueryRowContext(ctx, `
		SELECT id, status FROM syntrofic_tex.compile_builds
		WHERE project_id = $1 AND user_id = $2 AND status IN ('queued', 'running')
		FOR UPDATE`, projectID, userID).Scan(&activeID, &activeStatus)
	if err == nil {
		if activeStatus == statusRunning {
			return "", false, errBusy
		}
		// Replace an unstarted queued snapshot in-place so the worker runs the latest edit.
		if _, err := tx.ExecContext(ctx, `
			UPDATE syntrofic_tex.compile_builds
			   SET revision = $2, input = $3, cache_key = $4, auxiliary_key = $5
			 WHERE id = $1 AND status = 'queued'`, activeID, input.Snapshot.Revision, data, cacheKey, auxKey); err != nil {
			return "", false, err
		}
		return activeID, false, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}

	if coalesce && allowCache {
		var inflightID string
		err = tx.QueryRowContext(ctx, `
			SELECT b.id FROM syntrofic_tex.compile_builds b
			WHERE b.project_id = $1 AND b.user_id <> $2 AND b.cache_key = $3
			  AND b.status IN ('queued', 'running')
			ORDER BY (b.status = 'running') DESC, b.created_at ASC LIMIT 1`, projectID, userID, cacheKey).Scan(&inflightID)
		if err == nil && inflightID != "" {
			return inflightID, true, tx.Commit()
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
		}
	}

	var hasWarmAux bool
	var recentUserBuilds int
	if err := tx.QueryRowContext(ctx, `
		SELECT
			EXISTS (SELECT 1 FROM syntrofic_tex.compile_auxiliaries WHERE project_id = $1 AND user_id = $2 AND source_key = $3),
			(SELECT count(*) FROM syntrofic_tex.compile_builds WHERE user_id = $2 AND created_at > CURRENT_TIMESTAMP - interval '60 seconds')`,
		projectID, userID, auxKey).Scan(&hasWarmAux, &recentUserBuilds); err != nil {
		return "", false, err
	}
	priority := 2
	switch {
	case recentUserBuilds >= 6 || (input.ColdCompile && recentUserBuilds >= 3):
		priority = 4
	case recentUserBuilds >= 3:
		priority = 3
	case !input.ColdCompile && (input.Draft || hasWarmAux):
		priority = 1
	}

	var random [12]byte
	rand.Read(random[:])
	buildID := hex.EncodeToString(random[:])
	var id string
	err = tx.QueryRowContext(ctx, `
		INSERT INTO syntrofic_tex.compile_builds (id, project_id, user_id, revision, input, cache_key, auxiliary_key, status)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'queued')
		ON CONFLICT (project_id, user_id) WHERE status IN ('queued', 'running') DO NOTHING
		RETURNING id`, buildID, projectID, userID, input.Snapshot.Revision, data, cacheKey, auxKey).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, errBusy
	}
	if err != nil {
		return "", false, err
	}
	job, err := s.queue.InsertTx(ctx, tx, compileArgs{BuildID: id, TimeoutSeconds: input.TimeoutSeconds}, &river.InsertOpts{
		Queue: queueName, MaxAttempts: 3, Priority: priority,
	})
	if err != nil {
		return "", false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE syntrofic_tex.compile_builds SET river_job_id = $1 WHERE id = $2`, job.Job.ID, id); err != nil {
		return "", false, err
	}
	return id, false, tx.Commit()
}

func cloneCachedBuildTx(ctx context.Context, tx *sql.Tx, donorID, projectID, userID string, revision int64, inputData []byte, cacheKey, auxKey string) (string, error) {
	var random [12]byte
	rand.Read(random[:])
	newID := hex.EncodeToString(random[:])
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.compile_builds
			(id, project_id, user_id, revision, input, cache_key, auxiliary_key, status, started_at, finished_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'success', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
		newID, projectID, userID, revision, inputData, cacheKey, auxKey); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.compile_artifacts (build_id, name, content, sha256)
		SELECT $1, name, content, sha256 FROM syntrofic_tex.compile_artifacts WHERE build_id = $2`,
		newID, donorID); err != nil {
		return "", err
	}
	if err := pruneUserBuildsTx(ctx, tx, projectID, userID); err != nil {
		return "", err
	}
	return newID, nil
}

func pruneUserBuildsTx(ctx context.Context, tx *sql.Tx, projectID, userID string) error {
	_, err := tx.ExecContext(ctx, `
		DELETE FROM syntrofic_tex.compile_builds
		 WHERE project_id = $1 AND user_id = $2
		   AND status NOT IN ('queued', 'running')
		   AND id NOT IN (
		       SELECT id FROM (
		           (SELECT id FROM syntrofic_tex.compile_builds
		             WHERE project_id = $1 AND user_id = $2
		               AND status NOT IN ('queued', 'running')
		             ORDER BY finished_at DESC NULLS LAST, created_at DESC, id DESC
		             LIMIT 3)
		           UNION
		           (SELECT id FROM syntrofic_tex.compile_builds
		             WHERE project_id = $1 AND user_id = $2
		               AND status = 'success'
		             ORDER BY finished_at DESC NULLS LAST, created_at DESC, id DESC
		             LIMIT 1)
		       ) retained
		   )`, projectID, userID)
	return err
}

func previewKeyHash(input Input) (string, error) {
	input.ColdCompile = false
	hash := sha256.New()
	hash.Write([]byte("tex-sandbox-v3\x00"))
	if err := json.NewEncoder(hash).Encode(input); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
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
		UPDATE syntrofic_tex.compile_builds SET cache_key = NULL, auxiliary_key = NULL
		WHERE project_id = $1 AND cache_key IS NOT NULL`, projectID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM syntrofic_tex.compile_auxiliaries WHERE project_id = $1 AND user_id = $2`, projectID, userID); err != nil {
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

func (s *Service) latestActiveForUser(ctx context.Context, userID, projectID string) (build, error) {
	var current build
	err := s.db.QueryRowContext(ctx, `
		SELECT b.id, b.user_id, b.status, b.revision, b.started_at, b.finished_at
		FROM syntrofic_tex.compile_builds b
		WHERE b.project_id = $1 AND b.user_id = $2 AND b.status IN ('queued', 'running')
		LIMIT 1`, projectID, userID).Scan(
		&current.ID, &current.UserID, &current.Status, &current.Revision, &current.StartedAt, &current.FinishedAt)
	return current, err
}

func (s *Service) latestSuccessful(ctx context.Context, userID, projectID string) (build, error) {
	var current build
	err := s.db.QueryRowContext(ctx, `
		SELECT b.id, b.user_id, b.status, b.revision, b.started_at, b.finished_at
		FROM syntrofic_tex.compile_builds b
		JOIN syntrofic_tex.project_members m ON m.project_id = b.project_id AND m.user_id = $2
		    AND syntrofic_tex.project_membership_active(m.project_id,m.user_id)
		WHERE b.project_id = $1 AND b.status = 'success'
		ORDER BY b.finished_at DESC NULLS LAST, b.id DESC LIMIT 1`, projectID, userID).Scan(
		&current.ID, &current.UserID, &current.Status, &current.Revision, &current.StartedAt, &current.FinishedAt)
	return current, err
}

func (s *Service) wait(ctx context.Context, userID, projectID, buildID string) (build, error) {
	wake, unsub := s.subscribe("build:" + buildID)
	defer unsub()
	interval := 100 * time.Millisecond
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		current, err := s.get(ctx, userID, projectID, buildID)
		if err != nil || !current.active() {
			return current, err
		}
		timer.Reset(interval)
		select {
		case <-ctx.Done():
			return build{}, ctx.Err()
		case <-wake:
		case <-timer.C:
			interval = nextPollInterval(interval, 750*time.Millisecond)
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
	var buildID string
	var jobID int64
	err = tx.QueryRowContext(ctx, `
		UPDATE syntrofic_tex.compile_builds SET status = 'terminated', finished_at = CURRENT_TIMESTAMP
		WHERE project_id = $1 AND user_id = $2 AND status IN ('queued', 'running')
		RETURNING id, river_job_id`, projectID, userID).Scan(&buildID, &jobID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := s.queue.JobCancelTx(ctx, tx, jobID); err != nil && !errors.Is(err, river.ErrNotFound) {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.notify("build:" + buildID)
	return nil
}

func (s *Service) claim(ctx context.Context, buildID string, attempt int) (Input, error) {
	var input Input
	var userID, auxKey string
	var data, cache []byte
	err := s.db.QueryRowContext(ctx, `
		UPDATE syntrofic_tex.compile_builds b SET status = 'running',
			attempt = $2, started_at = coalesce(started_at, CURRENT_TIMESTAMP)
		WHERE id = $1 AND status IN ('queued', 'running') AND attempt < $2
		  AND EXISTS (SELECT 1 FROM syntrofic_tex.project_members m WHERE m.project_id = b.project_id AND m.user_id = b.user_id
		      AND syntrofic_tex.project_membership_active(m.project_id,m.user_id))
		RETURNING b.user_id, coalesce(b.auxiliary_key, ''), input, (SELECT a.files FROM syntrofic_tex.compile_auxiliaries a
		    WHERE a.project_id = b.project_id AND a.user_id = b.user_id AND a.source_key = b.auxiliary_key)`,
		buildID, attempt).Scan(&userID, &auxKey, &data, &cache)
	if err != nil {
		return input, err
	}
	if err := json.Unmarshal(data, &input); err != nil {
		return Input{}, errors.New("invalid stored compile input")
	}
	input.UserID = userID
	input.AuxiliaryKey = auxKey
	if len(cache) != 0 && !input.ColdCompile && input.Execution.Image != "" {
		if err := json.Unmarshal(cache, &input.AuxiliaryFiles); err != nil || !validAuxiliaries(input.AuxiliaryFiles) {
			input.AuxiliaryFiles = nil
		}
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
	var projectID, userID string
	var auxKey sql.NullString
	err = tx.QueryRowContext(ctx, `
		UPDATE syntrofic_tex.compile_builds SET status = $3, finished_at = CURRENT_TIMESTAMP,
			cache_key = CASE WHEN $4 THEN NULL ELSE cache_key END,
			auxiliary_key = CASE WHEN $4 THEN NULL ELSE auxiliary_key END
		WHERE id = $1 AND attempt = $2 AND status = 'running'
		RETURNING project_id, user_id, auxiliary_key`, buildID, attempt, result.Status, result.OptimizationFallback).Scan(&projectID, &userID, &auxKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if result.Status == StatusSuccess && auxKey.Valid {
		if err := updateAuxiliaries(ctx, tx, projectID, userID, auxKey.String, result.AuxiliaryFiles); err != nil {
			return err
		}
	}
	for name, content := range result.Files {
		hash := sha256.Sum256(content)
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO syntrofic_tex.compile_artifacts (build_id, name, content, sha256)
			VALUES ($1, $2, $3, $4)`, buildID, name, content, hex.EncodeToString(hash[:])); err != nil {
			return err
		}
	}
	if err := pruneUserBuildsTx(ctx, tx, projectID, userID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.notify("build:" + buildID)
	return nil
}

func updateAuxiliaries(ctx context.Context, tx *sql.Tx, projectID, userID, key string, files map[string][]byte) error {
	if len(files) == 0 || !validAuxiliaries(files) {
		_, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.compile_auxiliaries WHERE project_id = $1 AND user_id = $2`,
			projectID, userID)
		return err
	}
	encoded, err := json.Marshal(files)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.compile_auxiliaries (project_id, user_id, source_key, files)
		SELECT $1, $2, $3, $4 WHERE syntrofic_tex.project_membership_active($1,$2)
		ON CONFLICT (project_id, user_id) DO UPDATE SET source_key=excluded.source_key, files=excluded.files`,
		projectID, userID, key, encoded)
	return err
}
