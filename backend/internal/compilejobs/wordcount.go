package compilejobs

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/riverqueue/river"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

const wordCountQueue = "tex_wordcount"

type WordCount struct {
	Encoding    string `json:"encode"`
	TextWords   int    `json:"textWords"`
	HeadWords   int    `json:"headWords"`
	Outside     int    `json:"outside"`
	Headers     int    `json:"headers"`
	Elements    int    `json:"elements"`
	MathInline  int    `json:"mathInline"`
	MathDisplay int    `json:"mathDisplay"`
	Errors      int    `json:"errors"`
	Messages    string `json:"messages"`
}

type wordCountExecutor interface {
	WordCount(context.Context, projects.Snapshot) (WordCount, error)
}

type wordCountArgs struct {
	ProjectID string `json:"project_id"`
	UserID    string `json:"user_id"`
	File      string `json:"file,omitempty"`
}

func (wordCountArgs) Kind() string { return "count_tex_words" }

type wordCountWorker struct {
	river.WorkerDefaults[wordCountArgs]
	service  *Service
	executor wordCountExecutor
}

type wordCountResult struct {
	Status int        `json:"status"`
	Count  *WordCount `json:"texcount,omitempty"`
}

func (*wordCountWorker) Timeout(*river.Job[wordCountArgs]) time.Duration { return time.Minute }

func (w *wordCountWorker) Work(ctx context.Context, job *river.Job[wordCountArgs]) error {
	args := job.Args
	snapshot, err := w.service.projects.SnapshotForWordCount(ctx, args.UserID, args.ProjectID)
	if errors.Is(err, projects.ErrForbidden) || errors.Is(err, projects.ErrNotFound) {
		return river.RecordOutput(ctx, wordCountResult{Status: http.StatusNotFound})
	}
	if err != nil {
		return errors.New("cannot load word count source")
	}
	input, err := prepareInput(snapshot, compileRequest{RootResourcePath: args.File})
	switch {
	case errors.Is(err, errInvalidMainFile):
		return river.RecordOutput(ctx, wordCountResult{Status: http.StatusNotFound})
	case errors.Is(err, errLargeInput):
		return river.RecordOutput(ctx, wordCountResult{Status: http.StatusRequestEntityTooLarge})
	case err != nil:
		return errors.New("invalid word count source")
	}
	count, err := w.executor.WordCount(ctx, input.Snapshot)
	if err != nil {
		return errors.New("TeXcount execution failed")
	}
	return river.RecordOutput(ctx, wordCountResult{Status: http.StatusOK, Count: &count})
}

func (s *Service) wordCountHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	projectID := r.PathValue("projectID")
	file := r.URL.Query().Get("file")
	if file == "" {
		file = r.URL.Query().Get("rootResourcePath")
	}
	file = strings.TrimPrefix(file, "/")
	if file != "" && !validRelativePath(file) {
		http.Error(w, "Invalid TeX file path", http.StatusBadRequest)
		return
	}
	if _, err := s.projects.OpenProject(r.Context(), userID, projectID); err != nil {
		writeHTTPError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 65*time.Second)
	defer cancel()
	var result wordCountResult
	err := s.runTool(ctx, wordCountQueue, wordCountArgs{ProjectID: projectID, UserID: userID, File: file}, &result)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	if _, err := s.projects.OpenProject(r.Context(), userID, projectID); err != nil {
		writeHTTPError(w, err)
		return
	}
	if result.Status != http.StatusOK || result.Count == nil {
		switch result.Status {
		case http.StatusNotFound:
			http.NotFound(w, r)
		case http.StatusRequestEntityTooLarge:
			http.Error(w, "Project sources exceed word count size limit", http.StatusRequestEntityTooLarge)
		default:
			writeHTTPError(w, errors.New("invalid word count response"))
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Count *WordCount `json:"texcount"`
	}{Count: result.Count})
}
