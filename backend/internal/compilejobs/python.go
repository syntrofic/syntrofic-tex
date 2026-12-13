package compilejobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/riverqueue/river"
	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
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
	if err := iam.LockUserExistsTx(ctx, tx, user); err != nil {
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
	return postgres.WithTx(ctx, s.db, func(tx *sql.Tx) ([]byte, error) {
		var projectID, userID string
		var data []byte
		if err := tx.QueryRowContext(ctx, `
			SELECT project_id, user_id, input FROM syntrofic_tex.python_runs
			 WHERE id = $1 AND status = 'queued' AND expires_at > CURRENT_TIMESTAMP
			 FOR UPDATE`, id).Scan(&projectID, &userID, &data); err != nil {
			return nil, err
		}
		active, err := projects.IsActiveMember(ctx, tx, projectID, userID)
		if err != nil {
			return nil, err
		}
		if !active {
			return nil, sql.ErrNoRows
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE syntrofic_tex.python_runs SET status = 'running' WHERE id = $1`, id); err != nil {
			return nil, err
		}
		return data, nil
	})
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
		var projectID, userID string
		err := s.db.QueryRowContext(ctx, `
			SELECT project_id, user_id FROM syntrofic_tex.python_runs
			 WHERE id = $1 AND status = 'running' AND expires_at > CURRENT_TIMESTAMP`, id).Scan(&projectID, &userID)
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
	var projectID, userID string
	err = tx.QueryRowContext(ctx, `
		SELECT project_id, user_id FROM syntrofic_tex.python_runs
		 WHERE id = $1 AND status = 'running' FOR UPDATE`, id).Scan(&projectID, &userID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	active, err := projects.IsActiveMember(ctx, tx, projectID, userID)
	if err != nil || !active {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE syntrofic_tex.python_runs
		   SET status = $2, result = $3, input = NULL, expires_at = CURRENT_TIMESTAMP + interval '10 minutes'
		 WHERE id = $1`, id, summary.Status, encoded); err != nil {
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

var pythonRunID = regexp.MustCompile(`^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)
var pythonDocumentID = regexp.MustCompile(`^[a-f0-9]{24}$`)

func (s *Service) RegisterPython(mux *http.ServeMux) {
	mux.HandleFunc("POST /project/{projectID}/python", pythonAuthenticated(s.startPythonHTTP))
	mux.HandleFunc("GET /project/{projectID}/python/{runID}/events", pythonAuthenticated(s.pythonEventsHTTP))
	mux.HandleFunc("DELETE /project/{projectID}/python/{runID}", pythonAuthenticated(s.cancelPythonHTTP))
	mux.HandleFunc("GET /project/{projectID}/python/{runID}/files/{number}", pythonAuthenticated(s.pythonFileHTTP))
}

func pythonAuthenticated(fn func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		user, ok := iam.UserID(r.Context())
		if !ok {
			http.Error(w, "Login required", http.StatusUnauthorized)
			return
		}
		if run := r.PathValue("runID"); run != "" && !pythonRunID.MatchString(run) {
			http.NotFound(w, r)
			return
		}
		fn(w, r, user)
	}
}

func (s *Service) startPythonHTTP(w http.ResponseWriter, r *http.Request, user string) {
	var input struct {
		Document string `json:"documentId"`
	}
	if err := httpapp.ReadJSONStrict(w, r, 8<<10, &input); err != nil || !pythonDocumentID.MatchString(input.Document) {
		http.Error(w, "Invalid Python document", http.StatusBadRequest)
		return
	}
	id, err := s.startPython(r.Context(), user, r.PathValue("projectID"), input.Document)
	if errors.Is(err, errPythonQueueFull) {
		http.Error(w, "Too many active Python runs", http.StatusTooManyRequests)
		return
	}
	if errors.Is(err, projects.ErrInvalid) {
		http.Error(w, "Python project input is too large", http.StatusBadRequest)
		return
	}
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]string{"id": id})
}

type pythonEventLine struct {
	Type     string `json:"type"`
	Sequence int64  `json:"sequence"`
	PythonLine
}

type pythonEventBatch struct {
	lines   []pythonEventLine
	summary pythonSummary
}

func (s *Service) pythonEventsHTTP(w http.ResponseWriter, r *http.Request, user string) {
	var after int64
	if cursor := r.URL.Query().Get("after"); cursor != "" {
		value, err := strconv.ParseInt(cursor, 10, 64)
		if err != nil || value < 0 {
			http.Error(w, "Invalid Python output cursor", http.StatusBadRequest)
			return
		}
		after = value
	}
	ctx, cancel := context.WithTimeout(r.Context(), 110*time.Second)
	defer cancel()
	project, run := r.PathValue("projectID"), r.PathValue("runID")
	batch, err := s.pythonEvents(ctx, user, project, run, after)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Now().Add(15 * time.Second))
	_ = controller.Flush()
	encoder := json.NewEncoder(w)
	wake, unsub := s.subscribe("python:" + run)
	defer unsub()
	const minPoll = 125 * time.Millisecond
	const maxPoll = 500 * time.Millisecond
	interval := minPoll
	timer := time.NewTimer(interval)
	defer timer.Stop()

	for {
		if len(batch.lines) != 0 {
			_ = controller.SetWriteDeadline(time.Now().Add(15 * time.Second))
			interval = minPoll
		}
		for _, entry := range batch.lines {
			if err := encoder.Encode(entry); err != nil {
				return
			}
			after = entry.Sequence
		}
		if len(batch.lines) == 0 && batch.summary.Type == "result" {
			_ = controller.SetWriteDeadline(time.Now().Add(15 * time.Second))
			_ = encoder.Encode(batch.summary)
			return
		}
		if len(batch.lines) != 0 {
			if err := controller.Flush(); err != nil {
				return
			}
		}
		timer.Reset(interval)
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-timer.C:
			interval = nextPollInterval(interval, maxPoll)
		}
		batch, err = s.pythonEvents(ctx, user, project, run, after)
		if err != nil {
			return
		}
	}
}

func (s *Service) pythonEvents(ctx context.Context, user, project, run string, after int64) (pythonEventBatch, error) {
	var batch pythonEventBatch
	active, err := projects.IsActiveMember(ctx, s.db, project, user)
	if err != nil {
		return batch, err
	}
	if !active {
		return batch, projects.ErrNotFound
	}
	var status string
	var lines, summary []byte
	err = s.db.QueryRowContext(ctx, `
		SELECT
		  CASE WHEN p.status IN ('queued','running') AND j.state = 'cancelled' THEN 'terminated'
		       WHEN p.status IN ('queued','running') AND j.state IN ('discarded','completed') THEN 'error'
		       ELSE p.status END,
		  coalesce(p.result, 'null'::jsonb),
		  coalesce((
		    SELECT jsonb_agg(jsonb_build_object('type','line','sequence',sequence,'stream',stream,'line',content)
		                     ORDER BY sequence)
		    FROM (
		      SELECT sequence, stream, content FROM syntrofic_tex.python_run_output
		      WHERE run_id = p.id AND sequence > $4 ORDER BY sequence LIMIT 256
		    ) events
		  ),'[]'::jsonb)
		FROM syntrofic_tex.python_runs p
		LEFT JOIN syntrofic_tex.river_job j ON j.id = p.job_id
		WHERE p.id = $1 AND p.user_id = $2 AND p.project_id = $3
		  AND p.expires_at > CURRENT_TIMESTAMP`,
		run, user, project, after).Scan(&status, &summary, &lines)
	if errors.Is(err, sql.ErrNoRows) {
		return batch, projects.ErrNotFound
	}
	if err != nil {
		return batch, err
	}
	if err := json.Unmarshal(lines, &batch.lines); err != nil {
		return batch, err
	}
	if status != statusQueued && status != statusRunning {
		if err := json.Unmarshal(summary, &batch.summary); err != nil {
			return batch, err
		}
		batch.summary.Type = "result"
		batch.summary.Status = status
		if batch.summary.Files == nil {
			batch.summary.Files = []pythonFileRef{}
		}
		if batch.summary.Imports == nil {
			batch.summary.Imports = []string{}
		}
	}
	return batch, nil
}

func (s *Service) cancelPythonHTTP(w http.ResponseWriter, r *http.Request, user string) {
	active, err := projects.IsActiveMember(r.Context(), s.db, r.PathValue("projectID"), user)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	if !active {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var job int64
	err = s.db.QueryRowContext(r.Context(), `
		UPDATE syntrofic_tex.python_runs p
		SET status = 'terminated', input = NULL, expires_at = CURRENT_TIMESTAMP + interval '10 minutes'
		WHERE p.id = $1 AND p.user_id = $2 AND p.project_id = $3
		  AND p.status IN ('queued','running') AND p.expires_at > CURRENT_TIMESTAMP
		RETURNING job_id`, r.PathValue("runID"), user, r.PathValue("projectID")).Scan(&job)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		writeHTTPError(w, err)
		return
	}
	if err == nil {
		s.cancelTool(r.Context(), job)
		s.notify("python:" + r.PathValue("runID"))
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) pythonFileHTTP(w http.ResponseWriter, r *http.Request, user string) {
	number, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || number < 0 || number >= maxPythonFiles {
		http.NotFound(w, r)
		return
	}
	active, err := projects.IsActiveMember(r.Context(), s.db, r.PathValue("projectID"), user)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	if !active {
		http.NotFound(w, r)
		return
	}
	var name string
	var content []byte
	err = s.db.QueryRowContext(r.Context(), `
		SELECT f.path, f.content FROM syntrofic_tex.python_runs p
		JOIN syntrofic_tex.python_run_files f ON f.run_id = p.id
		WHERE p.id = $1 AND p.user_id = $2 AND p.project_id = $3 AND f.number = $4
		  AND p.status = 'success' AND p.expires_at > CURRENT_TIMESTAMP`,
		r.PathValue("runID"), user, r.PathValue("projectID"), number).Scan(&name, &content)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(name)}))
	w.Header().Set("Content-Length", strconv.Itoa(len(content)))
	if r.Method != http.MethodHead {
		_, _ = w.Write(content)
	}
}
