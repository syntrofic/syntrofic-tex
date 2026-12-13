package compilejobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/riverqueue/river"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

const (
	pythonQueue        = "python_execution"
	maxPythonFiles     = 50
	maxPythonFileBytes = 50 << 20
	maxPythonFileTotal = 100 << 20
	maxPythonLogBytes  = 1 << 20
	maxPythonLogLines  = 5000
	maxPythonLine      = 16 << 10
	maxPythonRuns      = 4
)

var errPythonQueueFull = errors.New("too many active Python runs")

type PythonInput struct {
	Snapshot projects.Snapshot
	Script   string
}

type PythonLine struct {
	Stream string `json:"stream"`
	Line   string `json:"line"`
}

type PythonFile struct {
	Path    string
	Content []byte
}

type PythonResult struct {
	Status    string
	ErrorType string
	Imports   []string
	Files     []PythonFile
}

type pythonExecutor interface {
	RunPython(context.Context, PythonInput, func(PythonLine) error) (PythonResult, error)
}

type pythonArgs struct {
	ID string `json:"id"`
}

func (pythonArgs) Kind() string { return "run_python" }

type pythonWorker struct {
	river.WorkerDefaults[pythonArgs]
	service  *Service
	executor pythonExecutor
}

func (*pythonWorker) Timeout(*river.Job[pythonArgs]) time.Duration { return 75 * time.Second }

const activePythonMember = `EXISTS (
	SELECT 1 FROM syntrofic_tex.project_members m
	WHERE m.project_id = p.project_id AND m.user_id = p.user_id
	  AND syntrofic_tex.project_membership_active(m.project_id,m.user_id)
)`

func (s *Service) startPython(ctx context.Context, user, project, document string) (string, error) {
	snapshot, err := s.projects.SnapshotForWordCount(ctx, user, project)
	if err != nil {
		return "", err
	}
	index := slices.IndexFunc(snapshot.Files, func(file projects.SnapshotFile) bool {
		return file.ID == document && file.Kind == "doc" && strings.HasSuffix(strings.ToLower(file.Path), ".py")
	})
	if index < 0 {
		return "", projects.ErrNotFound
	}
	input := PythonInput{Snapshot: snapshot, Script: snapshot.Files[index].Path}
	encoded, err := json.Marshal(input)
	if err != nil {
		return "", err
	}
	if len(encoded) > maxInputSize {
		return "", projects.ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var account string
	if err := tx.QueryRowContext(ctx, `
		SELECT id FROM syntrofic_tex.users WHERE id = $1 FOR UPDATE`, user).Scan(&account); err != nil {
		return "", err
	}
	if err := lockMembership(ctx, tx, user, project); err != nil {
		return "", err
	}
	var active int
	if err := tx.QueryRowContext(ctx, `
		SELECT count(*) FROM syntrofic_tex.python_runs
		WHERE user_id = $1 AND status IN ('queued','running') AND expires_at > CURRENT_TIMESTAMP`,
		user).Scan(&active); err != nil {
		return "", err
	}
	if active >= maxPythonRuns {
		return "", errPythonQueueFull
	}
	id := conversionID()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.python_runs (id, project_id, user_id, document_id, status, input, expires_at)
		VALUES ($1,$2,$3,$4,'queued',$5,CURRENT_TIMESTAMP + interval '5 minutes')`,
		id, project, user, document, encoded); err != nil {
		return "", err
	}
	job, err := s.queue.InsertTx(ctx, tx, pythonArgs{ID: id}, &river.InsertOpts{Queue: pythonQueue, MaxAttempts: 1})
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE syntrofic_tex.python_runs SET job_id = $2 WHERE id = $1`, id, job.Job.ID); err != nil {
		return "", err
	}
	return id, tx.Commit()
}

func (w *pythonWorker) Work(ctx context.Context, job *river.Job[pythonArgs]) error {
	id := job.Args.ID
	data, err := w.service.claimPython(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return errors.New("cannot claim Python job")
	}
	var input PythonInput
	if err := json.Unmarshal(data, &input); err != nil {
		return errors.New("invalid saved Python input")
	}
	runCtx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		w.service.watchPython(runCtx, id, cancel)
	}()
	log := pythonLog{service: w.service, id: id}
	result, runErr := w.executor.RunPython(runCtx, input, func(line PythonLine) error {
		return log.write(runCtx, line)
	})
	interrupted := runCtx.Err()
	cancel()
	<-stopped
	switch {
	case errors.Is(interrupted, context.Canceled):
		result = PythonResult{Status: StatusTerminated}
	case errors.Is(interrupted, context.DeadlineExceeded) || errors.Is(runErr, context.DeadlineExceeded):
		result = PythonResult{Status: StatusTimedOut}
	case runErr != nil:
		result = PythonResult{Status: StatusError}
	}
	finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
	defer finishCancel()
	if err := w.service.finishPython(finishCtx, id, result); err != nil {
		return errors.New("cannot publish Python job result")
	}
	return nil
}

func (s *Service) claimPython(ctx context.Context, id string) ([]byte, error) {
	var data []byte
	err := s.db.QueryRowContext(ctx, `
		UPDATE syntrofic_tex.python_runs p SET status = 'running'
		WHERE p.id = $1 AND p.status = 'queued' AND p.expires_at > CURRENT_TIMESTAMP
		  AND `+activePythonMember+`
		RETURNING input`, id).Scan(&data)
	return data, err
}

func (s *Service) watchPython(ctx context.Context, id string, stop context.CancelFunc) {
	wake, unsub := s.subscribe("python:" + id)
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
			SELECT EXISTS (SELECT 1 FROM syntrofic_tex.python_runs p
			WHERE p.id = $1 AND p.status = 'running' AND p.expires_at > CURRENT_TIMESTAMP
			  AND `+activePythonMember+`)`, id).Scan(&active)
		if err == nil && !active {
			stop()
			return
		}
	}
}

type pythonLog struct {
	service *Service
	id      string
	bytes   int
	lines   int
}

// The executor emits from one ordered stream even when Python writes both pipes.
func (p *pythonLog) write(ctx context.Context, line PythonLine) error {
	if line.Stream != "stdout" && line.Stream != "stderr" && line.Stream != "info" {
		return nil
	}
	if p.lines >= maxPythonLogLines || p.bytes >= maxPythonLogBytes {
		return nil
	}
	line.Line = strings.ToValidUTF8(strings.ReplaceAll(line.Line, "\x00", ""), "\uFFFD")
	capacity := min(maxPythonLine, maxPythonLogBytes-p.bytes)
	if len(line.Line) > capacity {
		line.Line = line.Line[:capacity]
		for !utf8.ValidString(line.Line) {
			line.Line = line.Line[:len(line.Line)-1]
		}
	}
	p.bytes += len(line.Line)
	p.lines++
	_, err := p.service.db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.python_run_output (run_id, stream, content)
		SELECT id, $2, $3 FROM syntrofic_tex.python_runs WHERE id = $1 AND status = 'running'`,
		p.id, line.Stream, line.Line)
	if err == nil {
		p.service.notify("python:" + p.id)
	}
	return err
}

type pythonFileRef struct {
	Number int    `json:"number"`
	Path   string `json:"path"`
}

type pythonSummary struct {
	Type      string          `json:"type"`
	Status    string          `json:"status"`
	ErrorType string          `json:"errorType,omitempty"`
	Imports   []string        `json:"imports"`
	Files     []pythonFileRef `json:"files"`
}

func pythonResultSummary(result *PythonResult) pythonSummary {
	if result.Status != StatusSuccess {
		result.Files = nil
	}
	summary := pythonSummary{Type: "result", Status: result.Status, ErrorType: result.ErrorType,
		Imports: []string{}, Files: []pythonFileRef{}}
	switch summary.Status {
	case StatusSuccess, StatusFailure, StatusError, StatusTerminated, StatusTimedOut:
	default:
		summary.Status = StatusError
		result.Files = nil
	}
	for _, file := range result.Imports {
		if validRelativePath(file) && len(summary.Imports) < 200 {
			summary.Imports = append(summary.Imports, file)
		}
	}
	seen := make(map[string]bool, len(result.Files))
	total := 0
	valid := len(result.Files) <= maxPythonFiles
	for number, file := range result.Files {
		total += len(file.Content)
		if !validRelativePath(file.Path) || seen[file.Path] ||
			len(file.Content) > maxPythonFileBytes || total > maxPythonFileTotal {
			valid = false
			break
		}
		seen[file.Path] = true
		summary.Files = append(summary.Files, pythonFileRef{Number: number, Path: file.Path})
	}
	if !valid {
		result.Files = nil
		summary.Files = []pythonFileRef{}
		summary.Status = StatusFailure
		summary.ErrorType = "OutputLimitExceeded"
	}
	return summary
}

func (s *Service) finishPython(ctx context.Context, id string, result PythonResult) error {
	summary := pythonResultSummary(&result)
	encoded, err := json.Marshal(summary)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var saved string
	err = tx.QueryRowContext(ctx, `
		UPDATE syntrofic_tex.python_runs p
		SET status = $2, result = $3, input = NULL, expires_at = CURRENT_TIMESTAMP + interval '10 minutes'
		WHERE p.id = $1 AND p.status = 'running' AND `+activePythonMember+` RETURNING id`,
		id, summary.Status, encoded).Scan(&saved)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	for number, file := range result.Files {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO syntrofic_tex.python_run_files (run_id, number, path, content)
			VALUES ($1,$2,$3,$4)`, id, number, file.Path, file.Content)
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.notify("python:" + id)
	return nil
}

type pythonCleanupArgs struct{}

func (pythonCleanupArgs) Kind() string { return "expire_python_runs" }

type pythonCleanupWorker struct {
	river.WorkerDefaults[pythonCleanupArgs]
	db *sql.DB
}

func (w *pythonCleanupWorker) Work(ctx context.Context, _ *river.Job[pythonCleanupArgs]) error {
	_, err := w.db.ExecContext(ctx, `DELETE FROM syntrofic_tex.python_runs WHERE expires_at <= CURRENT_TIMESTAMP`)
	return err
}
