package compilejobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path"
	"strings"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type compileRequest struct {
	RootDocumentID      string `json:"rootDoc_id"`
	RootResourcePath    string `json:"rootResourcePath"`
	Compiler            string `json:"compiler"`
	Draft               bool   `json:"draft"`
	StopOnFirstError    bool   `json:"stopOnFirstError"`
	Png2PDF             *bool  `json:"png2pdf"`
	IncrementalCompiles *bool  `json:"incrementalCompilesEnabled"`
}

type response struct {
	Status             string            `json:"status"`
	OutputFiles        []outputFile      `json:"outputFiles"`
	OutputFilesArchive *outputFile       `json:"outputFilesArchive"`
	ValidationProblems map[string]string `json:"validationProblems,omitempty"`
	Timings            map[string]int64  `json:"timings,omitempty"`
	BuildID            string            `json:"buildId,omitempty"`
}

func (s *Service) Register(mux *http.ServeMux) {
	s.register(mux, func(r *http.Request) (string, bool) { return auth.ProjectUserID(r.Context(), r.PathValue("projectID")) })
}

func (s *Service) register(mux *http.ServeMux, userID func(*http.Request) (string, bool)) {
	handle := func(pattern string, fn func(http.ResponseWriter, *http.Request, string)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "private, no-store")
			user, ok := userID(r)
			if !ok {
				http.Error(w, "Login required", http.StatusUnauthorized)
				return
			}
			fn(w, r, user)
		})
	}
	handle("POST /project/{projectID}/compile", s.compileHTTP)
	handle("POST /project/{projectID}/compile/stop", s.cancelHTTP)
	handle("GET /project/{projectID}/compile/{buildID}", s.statusHTTP)
	handle("GET /project/{projectID}/output/cached/output.overleaf.json", s.cachedOutputHTTP)
	handle("GET /project/{projectID}/sync/code", s.syncHTTP(true))
	handle("GET /project/{projectID}/sync/pdf", s.syncHTTP(false))
	handle("GET /project/{projectID}/wordcount", s.wordCountHTTP)
	handle("DELETE /project/{projectID}/output", s.clearPreviewHTTP)
	handle("GET /project/{projectID}/build/{buildID}/output/{filename}", s.artifactHTTP)
	handle("GET /project/{projectID}/user/{compileUserID}/build/{buildID}/output/{filename}", s.artifactHTTP)
	handle("GET /download/project/{projectID}/build/{buildID}/output/output.pdf", s.downloadPDF)
}

func (s *Service) compileHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	var options compileRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	err := dec.Decode(&options)
	if err != nil && !errors.Is(err, io.EOF) {
		http.Error(w, "Invalid compile request", http.StatusBadRequest)
		return
	}
	if err == nil && !errors.Is(dec.Decode(new(any)), io.EOF) {
		http.Error(w, "Invalid compile request", http.StatusBadRequest)
		return
	}
	projectID := r.PathValue("projectID")
	snapshot, err := s.projects.SnapshotForCompile(r.Context(), userID, projectID)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	input, err := prepareInput(snapshot, options)
	switch {
	case errors.Is(err, errInvalidMainFile):
		writeJSON(w, response{Status: "validation-problems", ValidationProblems: map[string]string{"mainFile": "no main file specified"}})
		return
	case errors.Is(err, errLargeInput):
		writeJSON(w, response{Status: "project-too-large"})
		return
	case err != nil:
		http.Error(w, "Invalid compile input", http.StatusBadRequest)
		return
	}
	input.FileLineErrors = r.URL.Query().Get("file_line_errors") == "true"
	input.ColdCompile = options.IncrementalCompiles != nil && !*options.IncrementalCompiles
	// The cache key covers the full snapshot and compile options, so any
	// compile that is not an explicit cold (from-scratch) build may reuse a
	// previous successful result for identical input. ColdCompile stays the
	// escape hatch the editor's "recompile from scratch" action sets.
	allowCache := !input.ColdCompile
	id, err := s.submit(r.Context(), userID, input, allowCache)
	if errors.Is(err, errUnsupportedImage) {
		writeJSON(w, response{Status: StatusError})
		return
	}
	if errors.Is(err, errBusy) {
		writeJSON(w, response{Status: "too-recently-compiled"})
		return
	}
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.compileWaitTimeout(input))
	defer cancel()
	completed, err := s.wait(ctx, userID, projectID, id)
	if errors.Is(err, context.DeadlineExceeded) && r.Context().Err() == nil {
		writeJSON(w, response{Status: StatusTimedOut, BuildID: id})
		return
	}
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	s.writeResult(w, r, userID, projectID, completed)
}

func prepareInput(snapshot projects.Snapshot, request compileRequest) (Input, error) {
	if request.Compiler != "" {
		switch request.Compiler {
		case "pdflatex", "latex", "xelatex", "lualatex":
			snapshot.Compiler = request.Compiler
		default:
			return Input{}, errInvalidInput
		}
	}
	if request.Png2PDF != nil {
		snapshot.Png2PDF = *request.Png2PDF
	}
	if len(snapshot.Files) > 4096 {
		return Input{}, errLargeInput
	}
	paths := make(map[string]bool, len(snapshot.Files))
	size := 0
	root := ""
	requestedPath := strings.TrimPrefix(request.RootResourcePath, "/")
	for _, file := range snapshot.Files {
		if !validRelativePath(file.Path) || paths[file.Path] {
			return Input{}, errInvalidInput
		}
		paths[file.Path] = true
		if file.Size() < 0 || file.Size() > maxInputSize-size {
			return Input{}, errLargeInput
		}
		size += file.Size()
		if file.Kind != "doc" {
			continue
		}
		switch {
		case request.RootDocumentID != "":
			if file.ID == request.RootDocumentID && (request.RootResourcePath == "" || file.Path == requestedPath) {
				root = file.Path
			}
		case request.RootResourcePath != "":
			if file.Path == requestedPath {
				root = file.Path
			}
		case file.Path == snapshot.RootDocumentPath:
			root = file.Path
		}
	}
	for name := range paths {
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if paths[parent] {
				return Input{}, errInvalidInput
			}
		}
	}
	if root == "" {
		return Input{}, errInvalidMainFile
	}
	snapshot.RootDocumentPath = root
	return Input{Snapshot: snapshot, Draft: request.Draft, StopOnFirstError: request.StopOnFirstError}, nil
}

func (s *Service) cancelHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	if err := s.cancel(r.Context(), userID, r.PathValue("projectID")); err != nil {
		writeHTTPError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Service) clearPreviewHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	if err := s.clearPreview(r.Context(), userID, r.PathValue("projectID")); err != nil {
		writeHTTPError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Service) statusHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	projectID := r.PathValue("projectID")
	current, err := s.get(r.Context(), userID, projectID, r.PathValue("buildID"))
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	s.writeResult(w, r, userID, projectID, current)
}

func (s *Service) cachedOutputHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	projectID := r.PathValue("projectID")
	current, err := s.latestSuccessful(r.Context(), userID, projectID)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	s.writeResult(w, r, userID, projectID, current)
}

func writeJSON(w http.ResponseWriter, value response) {
	if value.OutputFiles == nil {
		value.OutputFiles = []outputFile{}
	}
	_ = httpapp.WriteJSON(w, http.StatusOK, value)
}

func writeHTTPError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, projects.ErrForbidden):
		http.Error(w, "Project access denied", http.StatusForbidden)
	case errors.Is(err, projects.ErrNotFound), errors.Is(err, sql.ErrNoRows):
		http.Error(w, "Not found", http.StatusNotFound)
	case errors.Is(err, context.Canceled):
		return
	default:
		http.Error(w, "Compilation temporarily unavailable", http.StatusServiceUnavailable)
	}
}
