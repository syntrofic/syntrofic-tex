package compilejobs

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
	"github.com/syntrofic/syntrofic-tex/backend/internal/blobstore"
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
	ColdCompile      bool                                                        `json:",omitempty"`
	AuxiliaryFiles   map[string][]byte                                           `json:"-"`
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
	return &Service{db: db, projects: projectService, blobs: blobs, queue: client}, nil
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
	maxTimeout := max(compileTimeout(catalog, 0), time.Duration(accountfeatures.MaxCompileTimeout)*time.Second)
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
	if !utf8.ValidString(name) || len(name) > 4096 || strings.Contains(name, "\\") ||
		strings.IndexFunc(name, unicode.IsControl) != -1 {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." || len(part) > 255 {
			return false
		}
	}
	return true
}
