package compilejobs

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/riverqueue/river"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type compileWorker struct {
	river.WorkerDefaults[compileArgs]
	service  *Service
	executor Executor
}

func (w *compileWorker) Timeout(job *river.Job[compileArgs]) time.Duration {
	return compileTimeout(w.service.projects.CompileProfiles(), job.Args.TimeoutSeconds) + time.Minute
}

func (w *compileWorker) Work(ctx context.Context, job *river.Job[compileArgs]) error {
	buildID := job.Args.BuildID
	input, err := w.service.claim(ctx, buildID, job.Attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return errors.New("cannot load compile job input")
	}
	if input.BuildID != buildID {
		return errors.New("compile job input does not match its build")
	}
	runCtx, cancel := context.WithCancel(ctx)
	// database/sql River drivers poll the queue rather than listen for
	// cancellation notifications. Recheck the committed build during execution.
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		w.service.watchBuild(runCtx, buildID, job.Attempt, cancel)
	}()
	result, runErr := w.execute(runCtx, input)
	interrupted := runCtx.Err()
	cancel()
	<-stopped

	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		return errors.New("compile worker interrupted")
	case errors.Is(interrupted, context.DeadlineExceeded) || errors.Is(runErr, context.DeadlineExceeded):
		result.Status = StatusTimedOut
	case errors.Is(interrupted, context.Canceled):
		result = Result{Status: StatusTerminated}
	case runErr != nil && job.Attempt < job.MaxAttempts:
		return errors.New("compile executor temporarily unavailable")
	case runErr != nil:
		result = Result{Status: StatusError}
	}
	if err := validateResult(result); err != nil {
		result = Result{Status: StatusError}
	}
	finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
	defer finishCancel()
	if err := w.service.finish(finishCtx, buildID, job.Attempt, result); err != nil {
		return errors.New("cannot publish compile job result")
	}
	return nil
}

func (w *compileWorker) execute(ctx context.Context, input Input) (Result, error) {
	if se, ok := w.executor.(StreamingImageExecutor); ok && se.StreamsSnapshotImages() {
		input.ResolveImage = w.service.projects.ResolveImage
	} else if err := resolveSnapshotImages(ctx, w.service.projects, &input.Snapshot); err != nil {
		return Result{}, err
	}
	result, err := w.executor.Compile(ctx, input)
	if err == nil && len(input.AuxiliaryFiles) > 0 &&
		(result.Status == StatusFailure || result.Status == StatusStoppedOnFirstError) {
		// Old auxiliary commands may refer to macros removed by the edit.
		// Retry with fresh state before reporting an error in the new source.
		input.AuxiliaryFiles = nil
		return w.executor.Compile(ctx, input)
	}
	return result, err
}

func resolveSnapshotImages(ctx context.Context, projectService *projects.Service, snapshot *projects.Snapshot) error {
	for i := range snapshot.Files {
		file := &snapshot.Files[i]
		if file.Image == nil {
			continue
		}
		content, err := projectService.ResolveImage(ctx, *file)
		if err != nil {
			return err
		}
		file.Content = content
	}
	return nil
}

func (s *Service) watchBuild(ctx context.Context, buildID string, attempt int, stop context.CancelFunc) {
	wake, unsub := s.subscribe("build:" + buildID)
	defer unsub()
	interval := 250 * time.Millisecond
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		timer.Reset(interval)
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-timer.C:
			interval = nextPollInterval(interval, 750*time.Millisecond)
		}
		var active bool
		err := s.db.QueryRowContext(ctx, `
			SELECT EXISTS (SELECT 1 FROM syntrofic_tex.compile_builds b
			    JOIN syntrofic_tex.project_members m ON m.project_id = b.project_id AND m.user_id = b.user_id
			        AND syntrofic_tex.project_membership_active(m.project_id,m.user_id)
			    WHERE b.id = $1 AND b.status = 'running' AND b.attempt = $2)`, buildID, attempt).Scan(&active)
		if err == nil && !active {
			stop()
			return
		}
	}
}

func validateResult(result Result) error {
	switch result.Status {
	case StatusSuccess, StatusFailure, StatusStoppedOnFirstError, StatusTimedOut, StatusTerminated, StatusError:
	default:
		return errors.New("invalid compile result status")
	}
	if result.Status == StatusSuccess && !bytes.HasPrefix(result.Files["output.pdf"], []byte("%PDF-")) {
		return errors.New("successful compilation lacks a PDF")
	}
	if len(result.Files) > 128 {
		return errors.New("too many compilation artifacts")
	}
	size := 0
	for name, data := range result.Files {
		if !validRelativePath(name) || strings.Contains(name, "/") || name == "output.zip" {
			return errors.New("invalid compilation artifact name")
		}
		if len(data) > maxOutputSize-size {
			return errors.New("compilation artifacts exceed size limit")
		}
		size += len(data)
	}
	return nil
}
