package compilejobs

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/riverqueue/river/rivertype"
	"github.com/syntrofic/syntrofic-tex/backend/internal/blobstore"
	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/texprofiles"
)

const (
	StatusSuccess             = "success"
	StatusFailure             = "failure"
	StatusStoppedOnFirstError = "stopped-on-first-error"
	StatusTimedOut            = "timedout"
	StatusTerminated          = "terminated"
	StatusError               = "error"

	statusQueued  = "queued"
	statusRunning = "running"
	queueName     = "tex_compile"
	queueSchema   = "syntrofic_tex"
	maxInputSize  = 64 << 20
	maxOutputSize = 64 << 20
	workerTimeout = 2 * time.Minute
)

// Input contains the exact project revision and options captured on submission.
type Input struct {
	BuildID          string `json:",omitempty"`
	UserID           string `json:"-"`
	AuxiliaryKey     string `json:"-"`
	Snapshot         projects.Snapshot
	Execution        texprofiles.Execution `json:",omitzero"`
	TimeoutSeconds   int                   `json:",omitempty"`
	Draft            bool
	StopOnFirstError bool
	FileLineErrors   bool
	ColdCompile      bool                                                         `json:",omitempty"`
	AuxiliaryFiles   map[string][]byte                                            `json:"-"`
	ResolveImage     func(context.Context, projects.SnapshotFile) ([]byte, error) `json:"-"`
}

// Result describes a terminal compilation. Files use the upstream output names.
// TeX failures return a status and, when present, logs. Infrastructure errors
// should be returned separately so River can retry without persisting the error text.
type Result struct {
	Status               string
	Files                map[string][]byte
	AuxiliaryFiles       map[string][]byte
	OptimizationFallback bool
}

type Executor interface {
	Compile(ctx context.Context, input Input) (Result, error)
}

// StreamingImageExecutor opts out of eagerly loading every project image into
// memory before Compile runs; executors load each image while streaming inputs.
type StreamingImageExecutor interface {
	Executor
	StreamsSnapshotImages() bool
}

var errUnsupportedImage = errors.New("project TeX Live image is not configured")

type attachedWorker struct {
	exec Executor
	sem  chan struct{}
}

func (w *attachedWorker) acquire(ctx context.Context) (func(), error) {
	select {
	case w.sem <- struct{}{}:
		return func() { <-w.sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type Service struct {
	db          *sql.DB
	projects    *projects.Service
	blobs       *blobstore.Store
	queue       *river.Client[*sql.Tx]
	conversions bool
	python      bool

	attached atomic.Pointer[attachedWorker]

	notifyMu sync.Mutex
	watchers map[string]map[chan struct{}]struct{}
}

func (s *Service) EnableDocumentConversions() {
	s.conversions = true
}

func (s *Service) EnablePython() {
	s.python = true
}

func New(db *sql.DB, projectService *projects.Service) (*Service, error) {
	if db == nil || projectService == nil {
		return nil, errors.New("compile service requires PostgreSQL and a project service")
	}
	blobs := projectService.BlobStore()
	if blobs == nil {
		var err error
		blobs, err = blobstore.FromEnv()
		if err != nil {
			return nil, err
		}
		if blobs == nil {
			blobs, err = blobstore.NewDirectory(filepath.Join(os.TempDir(), "syntrofic-tex-blobs"))
			if err != nil {
				return nil, err
			}
		}
	}
	client, err := river.NewClient(riverdatabasesql.New(db), &river.Config{Schema: queueSchema})
	if err != nil {
		return nil, err
	}
	svc := &Service{db: db, projects: projectService, blobs: blobs, queue: client}
	projectService.RegisterBlobReferenceChecker(IsBlobReferenced)
	return svc, nil
}

// IsBlobReferenced reports whether objectID is still referenced by stored build inputs,
// artifacts, or cached auxiliaries.
func IsBlobReferenced(ctx context.Context, q postgres.DBTX, objectID string) (bool, error) {
	var inUse bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM syntrofic_tex.compile_artifacts WHERE sha256=$1
		UNION ALL SELECT 1 FROM syntrofic_tex.compile_auxiliaries WHERE blob_sha256=$1
		UNION ALL SELECT 1 FROM syntrofic_tex.compile_builds WHERE input_sha256=$1
	)`, objectID).Scan(&inUse)
	return inUse, err
}

// Migrate installs River's tables after the application migrations create the schema.
func Migrate(ctx context.Context, db *sql.DB) error {
	migrator, err := rivermigrate.New(riverdatabasesql.New(db), &rivermigrate.Config{Schema: queueSchema})
	if err != nil {
		return err
	}
	for {
		applied, err := migrateOne(ctx, db, migrator)
		if err != nil || !applied {
			return err
		}
	}
}

func migrateOne(ctx context.Context, db *sql.DB, migrator *rivermigrate.Migrator[*sql.Tx]) (bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(758630531493614660)`); err != nil {
		return false, err
	}
	// River adds an enum value in one migration and reads it in the next.
	// PostgreSQL requires the first migration to commit before the second.
	result, err := migrator.MigrateTx(ctx, tx, rivermigrate.DirectionUp, &rivermigrate.MigrateOpts{MaxSteps: 1})
	if err != nil {
		return false, err
	}
	return len(result.Versions) > 0, tx.Commit()
}

type compileArgs struct {
	BuildID        string `json:"build_id"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
}

func (compileArgs) Kind() string { return "compile_project" }

// The browser and MCP both wait beyond the TeX limit to allow sandbox setup,
// cleanup, and publishing completed artifacts.
func (s *Service) compileWaitTimeout(input Input) time.Duration {
	return compileTimeout(s.projects.CompileProfiles(), input.Snapshot.CompileTimeoutSeconds) + time.Minute
}

func compileTimeout(catalog texprofiles.Catalog, captured int) time.Duration {
	if captured <= 0 {
		captured = catalog.CompileTimeoutSeconds()
	}
	return time.Duration(captured) * time.Second
}

func rescueStuckJobsAfter(catalog texprofiles.Catalog) time.Duration {
	maxTimeout := max(compileTimeout(catalog, 0), time.Duration(iam.MaxCompileTimeout)*time.Second)
	compileLimit := maxTimeout + time.Minute
	return max(compileLimit+2*time.Minute, workerTimeout+2*time.Minute, 5*time.Minute)
}

func (s *Service) RunWorker(ctx context.Context, executor Executor, concurrency int) error {
	if executor == nil || concurrency < 1 {
		return errors.New("compile worker requires an executor and positive concurrency")
	}
	s.attached.Store(&attachedWorker{exec: executor, sem: make(chan struct{}, concurrency)})
	defer s.attached.Store(nil)

	workers := river.NewWorkers()
	var periodic []*river.PeriodicJob
	river.AddWorker(workers, &compileWorker{service: s, executor: executor})
	queues := map[string]river.QueueConfig{queueName: {MaxWorkers: concurrency}}
	if preview, ok := executor.(templatePreviewExecutor); ok {
		river.AddWorker(workers, &templatePreviewWorker{service: s, executor: preview})
		queues[templatePreviewQueue] = river.QueueConfig{MaxWorkers: concurrency}
	}
	if s.conversions {
		pandoc, ok := executor.(conversionExecutor)
		if !ok {
			return errors.New("compile worker has no document conversion executor")
		}
		river.AddWorker(workers, &conversionWorker{service: s, executor: pandoc})
		river.AddWorker(workers, &conversionCleanupWorker{db: s.db})
		queues[conversionQueue] = river.QueueConfig{MaxWorkers: concurrency}
		periodic = append(periodic, river.NewPeriodicJob(
			river.PeriodicInterval(time.Minute),
			func() (river.JobArgs, *river.InsertOpts) {
				return conversionCleanupArgs{}, &river.InsertOpts{Queue: conversionQueue}
			},
			&river.PeriodicJobOpts{ID: "expire_document_conversions", RunOnStart: true},
		))
	}
	if s.python {
		python, ok := executor.(pythonExecutor)
		if !ok {
			return errors.New("compile worker has no Python executor")
		}
		river.AddWorker(workers, &pythonWorker{service: s, executor: python})
		river.AddWorker(workers, &pythonCleanupWorker{db: s.db})
		queues[pythonQueue] = river.QueueConfig{MaxWorkers: min(concurrency, 2)}
		periodic = append(periodic, river.NewPeriodicJob(
			river.PeriodicInterval(time.Minute),
			func() (river.JobArgs, *river.InsertOpts) {
				return pythonCleanupArgs{}, &river.InsertOpts{Queue: pythonQueue}
			},
			&river.PeriodicJobOpts{ID: "expire_python_runs", RunOnStart: true},
		))
	}
	worker, err := river.NewClient(riverdatabasesql.New(s.db), &river.Config{
		Schema: queueSchema, Workers: workers,
		Queues:               queues,
		PeriodicJobs:         periodic,
		JobTimeout:           workerTimeout,
		RescueStuckJobsAfter: rescueStuckJobsAfter(s.projects.CompileProfiles()),
	})
	if err != nil {
		return err
	}
	events, cancelEvents := worker.Subscribe(river.EventKindJobCompleted, river.EventKindJobCancelled, river.EventKindJobFailed)
	defer cancelEvents()
	eventCtx, stopEventReader := context.WithCancel(context.Background())
	eventDone := make(chan struct{})
	go func() {
		defer close(eventDone)
		for {
			select {
			case <-eventCtx.Done():
				return
			case ev, ok := <-events:
				if !ok {
					return
				}
				if ev != nil && ev.Job != nil {
					s.notify("job:" + strconv.FormatInt(ev.Job.ID, 10))
				}
			}
		}
	}()
	if err := worker.Start(ctx); err != nil {
		stopEventReader()
		<-eventDone
		return err
	}
	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	stopErr := worker.StopAndCancel(shutdownCtx)
	stopEventReader()
	<-eventDone
	if closer, ok := executor.(interface{ Close(context.Context) error }); ok {
		_ = closer.Close(shutdownCtx)
	}
	return stopErr
}

func validRelativePath(name string) bool {
	return kernel.ValidRelativePath(name)
}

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
		var projectID, userID string
		err := s.db.QueryRowContext(ctx, `
			SELECT b.project_id, b.user_id FROM syntrofic_tex.compile_builds b
			 WHERE b.id = $1 AND b.status = 'running' AND b.attempt = $2`, buildID, attempt).Scan(&projectID, &userID)
		if errors.Is(err, sql.ErrNoRows) {
			stop()
			return
		}
		if err == nil {
			if active, memberErr := projects.IsActiveMember(ctx, s.db, projectID, userID); memberErr == nil && !active {
				stop()
				return
			}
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

func (s *Service) subscribe(key string) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	s.notifyMu.Lock()
	if s.watchers == nil {
		s.watchers = make(map[string]map[chan struct{}]struct{})
	}
	group := s.watchers[key]
	if group == nil {
		group = make(map[chan struct{}]struct{})
		s.watchers[key] = group
	}
	group[ch] = struct{}{}
	s.notifyMu.Unlock()

	return ch, func() {
		s.notifyMu.Lock()
		if group := s.watchers[key]; group != nil {
			delete(group, ch)
			if len(group) == 0 {
				delete(s.watchers, key)
			}
		}
		s.notifyMu.Unlock()
	}
}

func (s *Service) notify(key string) {
	s.notifyMu.Lock()
	for ch := range s.watchers[key] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	s.notifyMu.Unlock()
}

func nextPollInterval(current, maximum time.Duration) time.Duration {
	if current <= 0 {
		return maximum
	}
	return min(current*2, maximum)
}

func (s *Service) runTool(ctx context.Context, queue string, args river.JobArgs, output any) error {
	inserted, err := s.queue.Insert(ctx, args, &river.InsertOpts{Queue: queue, MaxAttempts: 1})
	if err != nil {
		return err
	}
	return s.waitTool(ctx, inserted.Job.ID, output)
}

func (s *Service) waitTool(ctx context.Context, id int64, output any) error {
	wake, unsub := s.subscribe("job:" + strconv.FormatInt(id, 10))
	defer unsub()
	interval := 75 * time.Millisecond
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		job, err := s.queue.JobGet(ctx, id)
		if err != nil {
			s.cancelTool(ctx, id)
			return err
		}
		switch job.State {
		case rivertype.JobStateCancelled, rivertype.JobStateDiscarded:
			return errors.New("sandboxed tool failed")
		case rivertype.JobStateCompleted:
			if output == nil {
				return nil
			}
			var meta struct {
				Output json.RawMessage `json:"output"`
			}
			if err := json.Unmarshal(job.Metadata, &meta); err != nil {
				return err
			}
			return json.Unmarshal(meta.Output, output)
		}
		timer.Reset(interval)
		select {
		case <-ctx.Done():
			s.cancelTool(ctx, id)
			return ctx.Err()
		case <-wake:
		case <-timer.C:
			interval = nextPollInterval(interval, 600*time.Millisecond)
		}
	}
}

func (s *Service) cancelTool(ctx context.Context, id int64) {
	cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer stop()
	_, _ = s.queue.JobCancel(cleanup, id)
}
