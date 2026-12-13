package compilejobs

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/riverqueue/river"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

const readableArtifacts = `
	FROM syntrofic_tex.compile_artifacts a
	JOIN syntrofic_tex.compile_builds b ON b.id = a.build_id
	WHERE b.id = $1 AND b.project_id = $2`

type outputFile struct {
	Path      string      `json:"path"`
	URL       string      `json:"url"`
	Type      string      `json:"type"`
	Build     string      `json:"build"`
	Size      int64       `json:"size,omitempty"`
	ContentID string      `json:"contentId,omitempty"`
	Ranges    *[]struct{} `json:"ranges,omitempty"`
	CreatedAt *time.Time  `json:"createdAt,omitempty"`
}

func (s *Service) writeResult(w http.ResponseWriter, r *http.Request, userID, projectID string, current build) {
	value := response{Status: current.Status, BuildID: current.ID}
	if current.StartedAt.Valid && current.FinishedAt.Valid {
		value.Timings = map[string]int64{"compileE2E": current.FinishedAt.Time.Sub(current.StartedAt.Time).Milliseconds()}
	}
	if current.active() {
		writeJSON(w, value)
		return
	}
	active, err := projects.IsActiveMember(r.Context(), s.db, projectID, userID)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	if !active {
		writeHTTPError(w, projects.ErrNotFound)
		return
	}
	rows, err := s.db.QueryContext(r.Context(), `SELECT a.name, coalesce(a.byte_size, octet_length(a.content), 0), a.sha256`+readableArtifacts+` ORDER BY a.name`, current.ID, projectID)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var file outputFile
		var hash string
		if err := rows.Scan(&file.Path, &file.Size, &hash); err != nil {
			writeHTTPError(w, err)
			return
		}
		file.Build = current.ID
		file.Type = strings.TrimPrefix(path.Ext(file.Path), ".")
		file.URL = outputURL(projectID, current.ID, file.Path)
		if file.Path == "output.pdf" {
			file.ContentID = hash
			file.Ranges = &[]struct{}{}
			if current.FinishedAt.Valid {
				file.CreatedAt = &current.FinishedAt.Time
			}
		}
		value.OutputFiles = append(value.OutputFiles, file)
	}
	if err := rows.Err(); err != nil {
		writeHTTPError(w, err)
		return
	}
	if len(value.OutputFiles) != 0 {
		value.OutputFilesArchive = &outputFile{Path: "output.zip", Type: "zip", Build: current.ID, URL: outputURL(projectID, current.ID, "output.zip")}
	}
	writeJSON(w, value)
}

func outputURL(projectID, buildID, name string) string {
	return "/project/" + url.PathEscape(projectID) + "/build/" + url.PathEscape(buildID) + "/output/" + url.PathEscape(name)
}

func (s *Service) artifactHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	s.serveArtifact(w, r, userID, r.PathValue("filename"), false)
}

func (s *Service) downloadPDF(w http.ResponseWriter, r *http.Request, userID string) {
	s.serveArtifact(w, r, userID, "output.pdf", true)
}

func (s *Service) serveArtifact(w http.ResponseWriter, r *http.Request, userID, filename string, attachment bool) {
	if !validRelativePath(filename) || strings.Contains(filename, "/") {
		http.NotFound(w, r)
		return
	}
	projectID, buildID := r.PathValue("projectID"), r.PathValue("buildID")
	current, err := s.get(r.Context(), userID, projectID, buildID)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	if current.active() || (r.PathValue("compileUserID") != "" && r.PathValue("compileUserID") != current.UserID) {
		http.NotFound(w, r)
		return
	}
	if filename == "output.zip" {
		s.serveArchive(w, r, userID, projectID, buildID)
		return
	}
	var hash string
	var size int64
	var hasInline bool
	var magic []byte
	err = s.db.QueryRowContext(r.Context(), `
		SELECT a.sha256, coalesce(a.byte_size, octet_length(a.content), 0), a.content IS NOT NULL,
		       CASE WHEN a.content IS NOT NULL AND right(a.name, 4) = '.pdf' THEN substring(a.content FROM 1 FOR 5) ELSE NULL END`+
		readableArtifacts+` AND a.name = $3`, buildID, projectID, filename).Scan(&hash, &size, &hasInline, &magic)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	etag := `"` + hash + `"`
	w.Header().Set("ETag", etag)
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) && ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	contentType := artifactContentType(filename, magic)
	if !hasInline {
		if rc, _, ok, openErr := s.openArtifactReadSeeker(r.Context(), hash, false); openErr == nil && ok {
			defer rc.Close()
			if path.Ext(filename) == ".pdf" {
				var head [5]byte
				if n, _ := io.ReadFull(rc, head[:]); n > 0 {
					contentType = artifactContentType(filename, head[:n])
				}
				if _, seekErr := rc.Seek(0, io.SeekStart); seekErr != nil {
					writeHTTPError(w, seekErr)
					return
				}
			}
			setDownloadHeaders(w, filename, contentType, attachment || contentType == "application/octet-stream")
			if r.Method == http.MethodHead && r.Header.Get("Range") == "" {
				if !current.FinishedAt.Time.IsZero() {
					w.Header().Set("Last-Modified", current.FinishedAt.Time.UTC().Format(http.TimeFormat))
				}
				w.Header().Set("Accept-Ranges", "bytes")
				w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
				w.WriteHeader(http.StatusOK)
				return
			}
			http.ServeContent(w, r, filename, current.FinishedAt.Time, rc)
			return
		}
	}
	var inline []byte
	if hasInline {
		err = s.db.QueryRowContext(r.Context(), `SELECT a.content`+readableArtifacts+` AND a.name = $3`, buildID, projectID, filename).Scan(&inline)
		if err != nil {
			writeHTTPError(w, err)
			return
		}
	}
	artifact, err := s.readArtifactBytes(r.Context(), hash, inline)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	contentType = artifactContentType(filename, artifact)
	setDownloadHeaders(w, filename, contentType, attachment || contentType == "application/octet-stream")
	if r.Method == http.MethodHead && r.Header.Get("Range") == "" {
		if !current.FinishedAt.Time.IsZero() {
			w.Header().Set("Last-Modified", current.FinishedAt.Time.UTC().Format(http.TimeFormat))
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.FormatInt(int64(len(artifact)), 10))
		w.WriteHeader(http.StatusOK)
		return
	}
	http.ServeContent(w, r, filename, current.FinishedAt.Time, bytes.NewReader(artifact))
}

func artifactContentType(filename string, contentPrefix []byte) string {
	switch path.Ext(filename) {
	case ".pdf":
		if len(contentPrefix) >= 5 && bytes.Equal(contentPrefix[:5], []byte("%PDF-")) {
			return "application/pdf"
		}
	case ".log", ".blg", ".bbl", ".aux", ".toc", ".idx", ".ind", ".ilg", ".gls", ".glo", ".glg", ".bcf", ".xml", ".acn", ".acr", ".alg", ".fls", ".lof", ".lot", ".out":
		return "text/plain; charset=utf-8"
	case ".gz":
		return "application/gzip"
	}
	return "application/octet-stream"
}

func ifNoneMatchMatches(header, targetETag string) bool {
	if header == "" {
		return false
	}
	for {
		header = strings.TrimLeft(header, " \t,")
		if header == "" {
			return false
		}
		if header[0] == '*' {
			return true
		}
		if strings.HasPrefix(header, "W/") {
			header = header[2:]
		}
		if len(header) == 0 || header[0] != '"' {
			return false
		}
		end := strings.IndexByte(header[1:], '"')
		if end < 0 {
			return false
		}
		if header[:end+2] == targetETag {
			return true
		}
		header = header[end+2:]
	}
}

type archiveItem struct {
	name   string
	sha256 string
	inline []byte
}

func (s *Service) serveArchive(w http.ResponseWriter, r *http.Request, userID, projectID, buildID string) {
	active, err := projects.IsActiveMember(r.Context(), s.db, projectID, userID)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	if !active {
		writeHTTPError(w, projects.ErrNotFound)
		return
	}
	rows, err := s.db.QueryContext(r.Context(), `SELECT a.name, a.sha256, a.content`+readableArtifacts+` ORDER BY a.name`, buildID, projectID)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	defer rows.Close()
	var items []archiveItem
	for rows.Next() {
		var item archiveItem
		if err := rows.Scan(&item.name, &item.sha256, &item.inline); err != nil {
			writeHTTPError(w, err)
			return
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		writeHTTPError(w, err)
		return
	}
	_ = rows.Close()

	bundle, err := s.archiveEntries(r.Context(), items)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	setDownloadHeaders(w, "output.zip", "application/zip", true)
	http.ServeContent(w, r, "output.zip", time.Time{}, bytes.NewReader(bundle))
}

func (s *Service) archiveEntries(ctx context.Context, items []archiveItem) ([]byte, error) {
	if len(items) == 0 {
		return nil, sql.ErrNoRows
	}
	var archive bytes.Buffer
	w := zip.NewWriter(&archive)
	for _, item := range items {
		if !validRelativePath(item.name) || strings.Contains(item.name, "/") || item.name == "output.zip" {
			return nil, errInvalidInput
		}
		data, err := s.readArtifactBytes(ctx, item.sha256, item.inline)
		if err != nil {
			return nil, err
		}
		entry, err := w.CreateHeader(&zip.FileHeader{Name: item.name, Method: zip.Store})
		if err != nil {
			return nil, err
		}
		if _, err := entry.Write(data); err != nil {
			return nil, err
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return archive.Bytes(), nil
}

func setDownloadHeaders(w http.ResponseWriter, filename, contentType string, attachment bool) {
	disposition := "inline"
	if attachment {
		disposition = "attachment"
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": filename}))
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

const templatePreviewQueue = "template_preview"

// TemplateBuild reads a successful build and the immutable files used to
// produce it. A publication can keep the same source and preview even when
// the project is edited while templates are being prepared.
func (s *Service) TemplateBuild(ctx context.Context, userID, projectID, buildID string) (projects.Snapshot, []byte, error) {
	active, err := projects.IsActiveMember(ctx, s.db, projectID, userID)
	if err != nil {
		return projects.Snapshot{}, nil, err
	}
	if !active {
		return projects.Snapshot{}, nil, projects.ErrNotFound
	}
	var input, pdfInline []byte
	var inputSHA, pdfSHA string
	err = s.db.QueryRowContext(ctx, `SELECT b.input, coalesce(b.input_sha256, ''), a.sha256, a.content`+readableArtifacts+
		` AND b.status = 'success' AND a.name = 'output.pdf'`, buildID, projectID).
		Scan(&input, &inputSHA, &pdfSHA, &pdfInline)
	if errors.Is(err, sql.ErrNoRows) {
		return projects.Snapshot{}, nil, projects.ErrNotFound
	}
	if err != nil {
		return projects.Snapshot{}, nil, err
	}
	pdf, err := s.readArtifactBytes(ctx, pdfSHA, pdfInline)
	if err != nil {
		return projects.Snapshot{}, nil, err
	}
	if inputSHA != "" && len(input) <= 2 && s.blobs != nil {
		compressed, err := s.blobs.ReadCAS(ctx, inputSHA)
		if err != nil {
			return projects.Snapshot{}, nil, err
		}
		input, err = decompressGzip(compressed, maxInputSize)
		if err != nil {
			return projects.Snapshot{}, nil, err
		}
	}
	var captured Input
	if err := json.Unmarshal(input, &captured); err != nil || captured.Snapshot.ProjectID != projectID ||
		!bytes.HasPrefix(pdf, []byte("%PDF-")) {
		return projects.Snapshot{}, nil, errors.New("invalid stored template build")
	}
	if err := resolveSnapshotImages(ctx, s.projects, &captured.Snapshot); err != nil {
		return projects.Snapshot{}, nil, err
	}
	return captured.Snapshot, pdf, nil
}

type templatePreviewArgs struct {
	ProjectID string `json:"project_id"`
	UserID    string `json:"user_id"`
	BuildID   string `json:"build_id"`
}

func (templatePreviewArgs) Kind() string { return "render_template_preview" }

type templatePreviewExecutor interface {
	RenderTemplatePreviews(context.Context, []byte) (preview, thumbnail []byte, err error)
}

type templatePreviewResult struct {
	Preview   []byte `json:"preview"`
	Thumbnail []byte `json:"thumbnail"`
}

type templatePreviewWorker struct {
	river.WorkerDefaults[templatePreviewArgs]
	service  *Service
	executor templatePreviewExecutor
}

func (*templatePreviewWorker) Timeout(*river.Job[templatePreviewArgs]) time.Duration {
	return 50 * time.Second
}

func (w *templatePreviewWorker) Work(ctx context.Context, job *river.Job[templatePreviewArgs]) error {
	args := job.Args
	preview, thumbnail, err := w.service.renderTemplatePreviewsWithExecutor(ctx, w.executor, args.UserID, args.ProjectID, args.BuildID)
	if err != nil {
		return err
	}
	return river.RecordOutput(ctx, templatePreviewResult{Preview: preview, Thumbnail: thumbnail})
}

func (s *Service) renderTemplatePreviewsWithExecutor(ctx context.Context, executor templatePreviewExecutor, userID, projectID, buildID string) ([]byte, []byte, error) {
	active, err := projects.IsActiveMember(ctx, s.db, projectID, userID)
	if err != nil || !active {
		return nil, nil, errors.New("cannot read authorized template build")
	}
	var pdfSHA string
	var pdfInline []byte
	err = s.db.QueryRowContext(ctx, `SELECT a.sha256, a.content`+readableArtifacts+
		` AND b.status = 'success' AND a.name = 'output.pdf'`, buildID, projectID).Scan(&pdfSHA, &pdfInline)
	if err != nil {
		return nil, nil, errors.New("cannot read authorized template build")
	}
	pdf, err := s.readArtifactBytes(ctx, pdfSHA, pdfInline)
	if err != nil || !bytes.HasPrefix(pdf, []byte("%PDF-")) {
		return nil, nil, errors.New("cannot read authorized template build")
	}
	preview, thumbnail, err := executor.RenderTemplatePreviews(ctx, pdf)
	if err != nil || len(preview) == 0 || len(thumbnail) == 0 || len(preview)+len(thumbnail) > 8<<20 {
		return nil, nil, errors.New("cannot render template preview")
	}
	return preview, thumbnail, nil
}

// RenderTemplatePreviews uses the same stored build as TemplateBuild. When an
// in-process worker is active, it renders directly under the worker semaphore
// without writing a River job row or polling PostgreSQL.
func (s *Service) RenderTemplatePreviews(ctx context.Context, userID, projectID, buildID string) ([]byte, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if aw := s.attached.Load(); aw != nil {
		if previewer, ok := aw.exec.(templatePreviewExecutor); ok {
			release, err := aw.acquire(ctx)
			if err != nil {
				return nil, nil, err
			}
			defer release()
			return s.renderTemplatePreviewsWithExecutor(ctx, previewer, userID, projectID, buildID)
		}
	}
	var output templatePreviewResult
	err := s.runTool(ctx, templatePreviewQueue, templatePreviewArgs{
		ProjectID: projectID, UserID: userID, BuildID: buildID,
	}, &output)
	return output.Preview, output.Thumbnail, err
}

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
	current, err := s.submitAndWait(ctx, userID, input, allowCached)
	switch {
	case errors.Is(err, errUnsupportedImage):
		result.Status = StatusError
		return result, nil
	case errors.Is(err, errBusy):
		result.Status = "too-recently-compiled"
		return result, nil
	case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
		active, _ := s.latestActiveForUser(ctx, userID, projectID)
		result.BuildID, result.Status = active.ID, StatusTimedOut
		return result, nil
	case err != nil:
		return result, err
	}
	result.BuildID, result.Status = current.ID, current.Status
	active, err := projects.IsActiveMember(ctx, s.db, projectID, userID)
	if err != nil || !active {
		return result, err
	}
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
	active, err := projects.IsActiveMember(ctx, s.db, projectID, userID)
	if err != nil {
		return nil, err
	}
	if !active {
		return nil, projects.ErrNotFound
	}
	var sha string
	var inline []byte
	err = s.db.QueryRowContext(ctx, `SELECT a.sha256, a.content`+readableArtifacts+`
		AND b.user_id = $3 AND b.status NOT IN ('queued', 'running') AND a.name = $4`,
		buildID, projectID, userID, filename).Scan(&sha, &inline)
	if err != nil {
		return nil, err
	}
	return s.readArtifactBytes(ctx, sha, inline)
}

// HasProjectBuildArtifact checks link eligibility without loading output bytes.
func (s *Service) HasProjectBuildArtifact(ctx context.Context, userID, projectID, buildID, filename string) error {
	if !validRelativePath(filename) || strings.Contains(filename, "/") {
		return projects.ErrInvalid
	}
	active, err := projects.IsActiveMember(ctx, s.db, projectID, userID)
	if err != nil {
		return err
	}
	if !active {
		return projects.ErrNotFound
	}
	var exists bool
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1`+readableArtifacts+`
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

// ProjectWordCount counts the requested saved document directly in Go from the confirmed snapshot.
func (s *Service) ProjectWordCount(ctx context.Context, userID, projectID, file string) (WordCount, error) {
	if file != "" && !validRelativePath(file) {
		return WordCount{}, projects.ErrInvalid
	}
	snapshot, err := s.projects.SnapshotForWordCount(ctx, userID, projectID)
	if err != nil {
		return WordCount{}, err
	}
	input, err := prepareInput(snapshot, compileRequest{RootResourcePath: file})
	switch {
	case errors.Is(err, errInvalidMainFile):
		return WordCount{}, projects.ErrNotFound
	case errors.Is(err, errLargeInput):
		return WordCount{}, errLargeInput
	case err != nil:
		return WordCount{}, errors.New("invalid word count source")
	}
	return EvalWordCount(input.Snapshot)
}
