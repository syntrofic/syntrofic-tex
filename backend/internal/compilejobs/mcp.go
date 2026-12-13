package compilejobs

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

// ProjectBuild describes a saved compilation and its available output names.
type ProjectBuild struct {
	Status      string   `json:"status"`
	BuildID     string   `json:"buildId,omitempty"`
	OutputFiles []string `json:"outputFiles"`
}

// CompileProject submits the saved revision through the same worker as the editor.
func (s *Service) CompileProject(ctx context.Context, userID, projectID string) (ProjectBuild, error) {
	return s.compileProject(ctx, userID, projectID, false)
}

// CompileProjectCached reuses an already-completed build for the current saved revision when available.
func (s *Service) CompileProjectCached(ctx context.Context, userID, projectID string) (ProjectBuild, error) {
	return s.compileProject(ctx, userID, projectID, true)
}

func (s *Service) compileProject(ctx context.Context, userID, projectID string, allowCached bool) (ProjectBuild, error) {
	result := ProjectBuild{OutputFiles: []string{}}
	snapshot, err := s.projects.SnapshotForCompile(ctx, userID, projectID)
	if err != nil {
		return result, err
	}
	input, err := prepareInput(snapshot, compileRequest{})
	switch {
	case errors.Is(err, errInvalidMainFile):
		result.Status = "validation-problems"
	case errors.Is(err, errLargeInput):
		result.Status = "project-too-large"
	case err != nil:
		return result, err
	}
	if result.Status != "" {
		return result, nil
	}
	id, err := s.submit(ctx, userID, input, allowCached)
	switch {
	case errors.Is(err, errUnsupportedImage):
		result.Status = StatusError
		return result, nil
	case errors.Is(err, errBusy):
		result.Status = "too-recently-compiled"
		return result, nil
	case err != nil:
		return result, err
	}
	waitCtx, cancel := context.WithTimeout(ctx, s.compileWaitTimeout(input))
	defer cancel()
	current, err := s.wait(waitCtx, userID, projectID, id)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		result.BuildID, result.Status = id, StatusTimedOut
		return result, nil
	}
	if err != nil {
		return result, err
	}
	result.BuildID, result.Status = current.ID, current.Status
	rows, err := s.db.QueryContext(ctx, `SELECT a.name`+readableArtifacts+`
		AND b.user_id = $3 ORDER BY a.name`, current.ID, projectID, userID)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return result, err
		}
		result.OutputFiles = append(result.OutputFiles, name)
	}
	return result, rows.Err()
}

// ProjectBuildArtifact loads one terminal artifact produced by this account.
func (s *Service) ProjectBuildArtifact(ctx context.Context, userID, projectID, buildID, filename string) ([]byte, error) {
	if !validRelativePath(filename) || strings.Contains(filename, "/") || filename == "output.zip" {
		return nil, projects.ErrInvalid
	}
	var data []byte
	err := s.db.QueryRowContext(ctx, `SELECT a.content`+readableArtifacts+`
		AND b.user_id = $3 AND b.status NOT IN ('queued', 'running') AND a.name = $4`,
		buildID, projectID, userID, filename).Scan(&data)
	return data, err
}

// HasProjectBuildArtifact checks link eligibility without loading output bytes.
func (s *Service) HasProjectBuildArtifact(ctx context.Context, userID, projectID, buildID, filename string) error {
	if !validRelativePath(filename) || strings.Contains(filename, "/") {
		return projects.ErrInvalid
	}
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1`+readableArtifacts+`
		AND b.user_id = $3 AND b.status NOT IN ('queued', 'running') AND ($4 = 'output.zip' OR a.name = $4))`,
		buildID, projectID, userID, filename).Scan(&exists)
	if err == nil && !exists {
		return projects.ErrNotFound
	}
	return err
}

// DownloadProjectBuildArtifact serves an already authenticated or signed request
// using the editor's range response and archive handling.
func (s *Service) DownloadProjectBuildArtifact(w http.ResponseWriter, r *http.Request, userID, projectID, buildID, filename string) {
	request := r.Clone(r.Context())
	request.SetPathValue("projectID", projectID)
	request.SetPathValue("buildID", buildID)
	request.SetPathValue("compileUserID", userID)
	s.serveArtifact(w, request, userID, filename, true)
}

// ProjectWordCount counts the requested saved document in the TeX Live worker.
func (s *Service) ProjectWordCount(ctx context.Context, userID, projectID, file string) (WordCount, error) {
	if file != "" && !validRelativePath(file) {
		return WordCount{}, projects.ErrInvalid
	}
	if _, err := s.projects.OpenProject(ctx, userID, projectID); err != nil {
		return WordCount{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 65*time.Second)
	defer cancel()
	var result wordCountResult
	if err := s.runTool(ctx, wordCountQueue, wordCountArgs{ProjectID: projectID, UserID: userID, File: file}, &result); err != nil {
		return WordCount{}, err
	}
	if _, err := s.projects.OpenProject(ctx, userID, projectID); err != nil {
		return WordCount{}, err
	}
	switch result.Status {
	case http.StatusOK:
		if result.Count != nil {
			return *result.Count, nil
		}
	case http.StatusNotFound:
		return WordCount{}, projects.ErrNotFound
	case http.StatusRequestEntityTooLarge:
		return WordCount{}, errLargeInput
	}
	return WordCount{}, errors.New("invalid word count response")
}
