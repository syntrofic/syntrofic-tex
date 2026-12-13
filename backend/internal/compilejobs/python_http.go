package compilejobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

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
		user, ok := auth.UserID(r.Context())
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
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || decoder.Decode(new(any)) != io.EOF ||
		!pythonDocumentID.MatchString(input.Document) {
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
	var status string
	var lines, summary []byte
	err := s.db.QueryRowContext(ctx, `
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
		  AND p.expires_at > CURRENT_TIMESTAMP AND `+activePythonMember,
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
	var job int64
	err := s.db.QueryRowContext(r.Context(), `
		UPDATE syntrofic_tex.python_runs p
		SET status = 'terminated', input = NULL, expires_at = CURRENT_TIMESTAMP + interval '10 minutes'
		WHERE p.id = $1 AND p.user_id = $2 AND p.project_id = $3
		  AND p.status IN ('queued','running') AND p.expires_at > CURRENT_TIMESTAMP AND `+activePythonMember+`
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
	var name string
	var content []byte
	err = s.db.QueryRowContext(r.Context(), `
		SELECT f.path, f.content FROM syntrofic_tex.python_runs p
		JOIN syntrofic_tex.python_run_files f ON f.run_id = p.id
		WHERE p.id = $1 AND p.user_id = $2 AND p.project_id = $3 AND f.number = $4
		  AND p.status = 'success' AND p.expires_at > CURRENT_TIMESTAMP AND `+activePythonMember,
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
