package compilejobs

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/riverqueue/river"
	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

const (
	conversionQueue    = "document_conversion"
	MaxConversionBytes = 50 << 20
)

var errConversionLimit = errors.New("document conversion rate limit reached")

type ConversionInput struct {
	Format   string
	Document []byte
	Snapshot projects.Snapshot
}

type ConversionOutput struct {
	Artifact []byte
	Message  string
}

type conversionExecutor interface {
	ConvertDocument(context.Context, ConversionInput) (ConversionOutput, error)
}

type conversionArgs struct {
	ID string `json:"id"`
}

func (conversionArgs) Kind() string { return "convert_document" }

type conversionWorker struct {
	river.WorkerDefaults[conversionArgs]
	service  *Service
	executor conversionExecutor
}

func (*conversionWorker) Timeout(*river.Job[conversionArgs]) time.Duration { return 85 * time.Second }

func (w *conversionWorker) Work(ctx context.Context, job *river.Job[conversionArgs]) error {
	id := job.Args.ID
	var input ConversionInput
	var projectID sql.NullString
	var userID string
	var data []byte
	err := w.service.db.QueryRowContext(ctx, `
		SELECT c.format, c.project_id, c.user_id, c.input FROM syntrofic_tex.document_conversions c
		WHERE c.id = $1 AND c.input IS NOT NULL AND c.expires_at > CURRENT_TIMESTAMP`, id).Scan(&input.Format, &projectID, &userID, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return errors.New("cannot load saved document conversion input")
	}
	if projectID.Valid {
		active, err := projects.IsActiveMember(ctx, w.service.db, projectID.String, userID)
		if err != nil {
			return errors.New("cannot load saved document conversion input")
		}
		if !active {
			return nil
		}
		if err := json.Unmarshal(data, &input.Snapshot); err != nil || input.Snapshot.ProjectID != projectID.String {
			return errors.New("invalid saved project conversion input")
		}
		if err := resolveSnapshotImages(ctx, w.service.projects, &input.Snapshot); err != nil {
			return errors.New("cannot load project media for conversion")
		}
	} else {
		input.Document = data
	}
	artifact, message, err := w.service.executeConversion(ctx, w.executor, input)
	if err != nil {
		return err
	}
	if _, err := w.service.db.ExecContext(ctx, `
		UPDATE syntrofic_tex.document_conversions
		SET input = NULL, artifact = $2, failure = $3, expires_at = CURRENT_TIMESTAMP + interval '1 minute'
		WHERE id = $1 AND input IS NOT NULL`, id, artifact, message); err != nil {
		return errors.New("cannot publish converted document")
	}
	return nil
}

func (s *Service) executeConversion(ctx context.Context, executor conversionExecutor, input ConversionInput) ([]byte, string, error) {
	output, err := executor.ConvertDocument(ctx, input)
	if err != nil {
		return nil, "", errors.New("document conversion runtime unavailable")
	}
	size := len(output.Artifact)
	if size > MaxConversionBytes {
		output = ConversionOutput{Message: "The converted document is too large"}
		size = 0
	}
	if (size == 0) == (output.Message == "") {
		return nil, "", errors.New("invalid document conversion result")
	}
	message := strings.ToValidUTF8(strings.TrimSpace(output.Message), "\uFFFD")
	message = strings.ReplaceAll(message, "\x00", "")
	if size == 0 && message == "" {
		message = "Document conversion failed"
	}
	if size == 0 {
		output.Artifact = nil
	}
	for len(message) > 8192 {
		_, last := utf8.DecodeLastRuneInString(message)
		message = message[:len(message)-last]
	}
	return output.Artifact, message, nil
}

type savedConversion struct {
	ID           string
	DownloadName string
	Data         []byte
	Message      string
}

type conversionCleanupArgs struct{}

func (conversionCleanupArgs) Kind() string { return "expire_document_conversions" }

type conversionCleanupWorker struct {
	river.WorkerDefaults[conversionCleanupArgs]
	db *sql.DB
}

func (w *conversionCleanupWorker) Work(ctx context.Context, _ *river.Job[conversionCleanupArgs]) error {
	_, err := w.db.ExecContext(ctx, `DELETE FROM syntrofic_tex.document_conversions WHERE expires_at <= CURRENT_TIMESTAMP`)
	if err != nil {
		return err
	}
	_, err = w.db.ExecContext(ctx, `
		DELETE FROM syntrofic_tex.document_conversion_limits
		WHERE window_start <= CURRENT_TIMESTAMP - interval '1 minute'`)
	return err
}

func (s *Service) consumeConversionLimit(ctx context.Context, userID, scope string, maximum int) error {
	var allowed int
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO syntrofic_tex.document_conversion_limits AS previous (user_id, scope, window_start, hits)
		VALUES ($1, $2, CURRENT_TIMESTAMP, 1)
		ON CONFLICT (user_id, scope) DO UPDATE SET
		  window_start = CASE WHEN previous.window_start <= CURRENT_TIMESTAMP - interval '1 minute'
		     THEN CURRENT_TIMESTAMP ELSE previous.window_start END,
		  hits = CASE WHEN previous.window_start <= CURRENT_TIMESTAMP - interval '1 minute'
		     THEN 1 ELSE previous.hits + 1 END
		WHERE previous.window_start <= CURRENT_TIMESTAMP - interval '1 minute' OR previous.hits < $3
		RETURNING hits`, userID, scope, maximum).Scan(&allowed)
	if errors.Is(err, sql.ErrNoRows) {
		return errConversionLimit
	}
	return err
}

func conversionID() string {
	var value [16]byte
	rand.Read(value[:])
	value[6] = value[6]&0x0f | 0x40
	value[8] = value[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", value[:4], value[4:6], value[6:8], value[8:10], value[10:])
}

func (s *Service) startConversion(ctx context.Context, userID, projectID, format, name string, data []byte) (string, int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", 0, err
	}
	defer tx.Rollback()
	if projectID != "" {
		if err := lockMembership(ctx, tx, userID, projectID); err != nil {
			return "", 0, err
		}
	}
	id := conversionID()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.document_conversions (id, user_id, project_id, format, download_name, input, expires_at)
		VALUES ($1, $2, nullif($3, ''), $4, $5, $6, CURRENT_TIMESTAMP + interval '5 minutes')`, id, userID, projectID, format, name, data); err != nil {
		return "", 0, err
	}
	job, err := s.queue.InsertTx(ctx, tx, conversionArgs{ID: id}, &river.InsertOpts{Queue: conversionQueue, MaxAttempts: 1})
	if err != nil {
		return "", 0, err
	}
	return id, job.Job.ID, tx.Commit()
}

func (s *Service) convert(ctx context.Context, userID, projectID, format, name string, data []byte) (savedConversion, error) {
	ctx, cancel := context.WithTimeout(ctx, 95*time.Second)
	defer cancel()
	if aw := s.attached.Load(); aw != nil {
		if pandoc, ok := aw.exec.(conversionExecutor); ok {
			return s.convertDirect(ctx, aw, pandoc, userID, projectID, format, name, data)
		}
	}
	id, jobID, err := s.startConversion(ctx, userID, projectID, format, name, data)
	if err != nil {
		return savedConversion{}, err
	}
	if err := s.waitTool(ctx, jobID, nil); err != nil {
		s.removeConversion(ctx, id)
		return savedConversion{}, err
	}
	result, err := s.getConversion(ctx, userID, projectID, format, id)
	if projectID == "" || err != nil || result.Message != "" {
		s.removeConversion(ctx, id)
	}
	return result, err
}

func (s *Service) convertDirect(ctx context.Context, aw *attachedWorker, pandoc conversionExecutor, userID, projectID, format, name string, data []byte) (savedConversion, error) {
	input := ConversionInput{Format: format}
	if projectID != "" {
		active, err := projects.IsActiveMember(ctx, s.db, projectID, userID)
		if err != nil {
			return savedConversion{}, err
		}
		if !active {
			return savedConversion{}, projects.ErrForbidden
		}
		if err := json.Unmarshal(data, &input.Snapshot); err != nil || input.Snapshot.ProjectID != projectID {
			return savedConversion{}, errors.New("invalid project conversion input")
		}
		if err := resolveSnapshotImages(ctx, s.projects, &input.Snapshot); err != nil {
			return savedConversion{}, err
		}
	} else {
		input.Document = data
	}

	release, err := aw.acquire(ctx)
	if err != nil {
		return savedConversion{}, err
	}
	artifact, message, err := s.executeConversion(ctx, pandoc, input)
	release()
	if err != nil {
		return savedConversion{}, err
	}
	result := savedConversion{DownloadName: name, Data: artifact, Message: message}
	if projectID != "" && message == "" {
		active, err := projects.IsActiveMember(ctx, s.db, projectID, userID)
		if err != nil {
			return savedConversion{}, err
		}
		if active {
			id := conversionID()
			if _, err := s.db.ExecContext(ctx, `
				INSERT INTO syntrofic_tex.document_conversions (id, user_id, project_id, format, download_name, artifact, failure, expires_at)
				VALUES ($1, $2, $3, $4, $5, $6, '', CURRENT_TIMESTAMP + interval '1 minute')`,
				id, userID, projectID, format, name, artifact); err != nil {
				return savedConversion{}, err
			}
			result.ID = id
		}
	}
	return result, nil
}

func (s *Service) getConversion(ctx context.Context, userID, projectID, format, id string) (savedConversion, error) {
	if projectID != "" {
		active, err := projects.IsActiveMember(ctx, s.db, projectID, userID)
		if err != nil {
			return savedConversion{}, err
		}
		if !active {
			return savedConversion{}, sql.ErrNoRows
		}
	}
	result := savedConversion{ID: id}
	err := s.db.QueryRowContext(ctx, `
		SELECT c.download_name, c.artifact, c.failure FROM syntrofic_tex.document_conversions c
		WHERE c.id = $1 AND c.project_id IS NOT DISTINCT FROM nullif($3, '')
		  AND c.format = $4 AND c.input IS NULL AND c.expires_at > CURRENT_TIMESTAMP
		  AND ($3 <> '' OR c.user_id = $2)`, id, userID, projectID, format).
		Scan(&result.DownloadName, &result.Data, &result.Message)
	return result, err
}

func (s *Service) removeConversion(ctx context.Context, id string) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	_, _ = s.db.ExecContext(cleanup, `DELETE FROM syntrofic_tex.document_conversions WHERE id = $1`, id)
}

func conversionDownloadName(name, extension string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return r
		}
		return '_'
	}, name) + extension
}

var (
	validConversionID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

func (s *Service) RegisterDocumentConversions(mux *http.ServeMux) {
	handle := func(pattern string, handler func(http.ResponseWriter, *http.Request, string)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "private, no-store")
			userID, signedIn := iam.UserID(r.Context())
			if !signedIn {
				http.Error(w, "Login required", http.StatusUnauthorized)
				return
			}
			handler(w, r, userID)
		})
	}
	handle("POST /project/new/import-document", s.importDocumentHTTP)
	handle("POST /project/new/import-docx", s.importDocumentHTTP)
	for _, prefix := range []string{"/project", "/Project"} {
		base := prefix + "/{projectID}/download/conversion"
		handle("GET "+base+"/{format}", s.exportDocumentHTTP)
		handle("GET "+base+"/{conversionID}/{format}/build/{buildID}/output/{file}", s.downloadDocumentHTTP)
	}
}

type importDocumentResponse struct {
	Success   bool   `json:"success"`
	ProjectID string `json:"project_id,omitempty"`
	Error     string `json:"error,omitempty"`
}

func (s *Service) importDocumentHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	fail := func(status int, message string) {
		conversionJSON(w, status, importDocumentResponse{Error: message})
	}
	format := r.URL.Query().Get("type")
	if r.URL.Path == "/project/new/import-docx" {
		format = "docx"
	}
	if format != "docx" && format != "markdown" {
		fail(http.StatusBadRequest, "Invalid import type")
		return
	}
	if !s.allowConversion(w, r, userID, "import", 20, fail) {
		return
	}
	file, size, name, err := projects.ReceiveProjectUpload(w, r)
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	switch {
	case errors.Is(err, projects.ErrUploadTooLarge) || size > MaxConversionBytes:
		fail(http.StatusUnprocessableEntity, projects.ErrUploadTooLarge.Error())
		return
	case errors.Is(err, projects.ErrInvalid) || (err == nil && size == 0):
		fail(http.StatusBadRequest, "Invalid document upload")
		return
	case err != nil:
		fail(http.StatusInternalServerError, "Upload failed")
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, MaxConversionBytes+1))
	if err != nil || int64(len(data)) != size {
		fail(http.StatusBadRequest, "Unable to read the uploaded document")
		return
	}
	result, err := s.convert(r.Context(), userID, "", format, name, data)
	if err != nil {
		fail(http.StatusServiceUnavailable, "Document conversion is temporarily unavailable")
		return
	}
	if result.Message != "" {
		fail(http.StatusUnprocessableEntity, result.Message)
		return
	}
	archiveName := strings.TrimSuffix(name, path.Ext(name)) + ".zip"
	projectID, err := s.projects.ImportConvertedDocument(r.Context(), userID, archiveName, bytes.NewReader(result.Data), int64(len(result.Data)))
	switch {
	case errors.Is(err, projects.ErrImageStoreUnavailable):
		fail(http.StatusServiceUnavailable, "Project image storage is unavailable")
	case errors.Is(err, projects.ErrForbidden):
		fail(http.StatusForbidden, "Project access denied")
	case err != nil:
		fail(http.StatusUnprocessableEntity, "Could not create a project from the converted document")
	default:
		conversionJSON(w, http.StatusOK, importDocumentResponse{Success: true, ProjectID: projectID})
	}
}

func (s *Service) exportDocumentHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	format := r.PathValue("format")
	extension, contentType := convertedFileType(format)
	projectID := r.PathValue("projectID")
	if extension == "" || !kernel.ValidObjectID(projectID) {
		http.NotFound(w, r)
		return
	}
	if !s.allowConversion(w, r, userID, "export", 20, func(status int, message string) {
		conversionJSON(w, status, map[string]string{"error": message})
	}) {
		return
	}
	if !s.allowConversion(w, r, userID, "export:"+projectID, 5, func(status int, message string) {
		conversionJSON(w, status, map[string]string{"error": message})
	}) {
		return
	}
	snapshot, err := s.projects.SnapshotForCompile(r.Context(), userID, projectID)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	input, err := prepareInput(snapshot, compileRequest{RootResourcePath: r.URL.Query().Get("rootResourcePath")})
	if err != nil {
		conversionJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "Invalid project root or project exceeds the input size limit"})
		return
	}
	data, err := json.Marshal(input.Snapshot)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	result, err := s.convert(r.Context(), userID, projectID, format, conversionDownloadName(snapshot.Name, extension), data)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	if result.Message != "" {
		conversionJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": result.Message})
		return
	}
	if r.URL.Query().Get("responseFormat") == "json" {
		download := "/project/" + url.PathEscape(projectID) + "/download/conversion/" + result.ID +
			"/" + format + "/build/" + result.ID + "/output/result" + extension
		conversionJSON(w, http.StatusOK, map[string]string{"downloadUrl": download})
		return
	}
	writeConvertedDownload(w, r, result, contentType)
}

func (s *Service) downloadDocumentHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	format := r.PathValue("format")
	extension, contentType := convertedFileType(format)
	id := r.PathValue("conversionID")
	projectID := r.PathValue("projectID")
	if extension == "" || !validConversionID.MatchString(id) || r.PathValue("buildID") != id ||
		r.PathValue("file") != "result"+extension || !kernel.ValidObjectID(projectID) {
		http.NotFound(w, r)
		return
	}
	if !s.allowConversion(w, r, userID, "download:"+projectID, 30, func(status int, message string) {
		conversionJSON(w, status, map[string]string{"error": message})
	}) {
		return
	}
	result, err := s.getConversion(r.Context(), userID, projectID, format, id)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	if len(result.Data) == 0 {
		http.NotFound(w, r)
		return
	}
	writeConvertedDownload(w, r, result, contentType)
}

func (s *Service) allowConversion(w http.ResponseWriter, r *http.Request, userID, scope string, maximum int, fail func(int, string)) bool {
	err := s.consumeConversionLimit(r.Context(), userID, scope, maximum)
	switch {
	case errors.Is(err, errConversionLimit):
		w.Header().Set("Retry-After", "60")
		fail(http.StatusTooManyRequests, "Too many document conversion requests")
	case err != nil:
		fail(http.StatusServiceUnavailable, "Document conversion is temporarily unavailable")
	default:
		return true
	}
	return false
}

func convertedFileType(format string) (extension, contentType string) {
	switch format {
	case "docx":
		return ".docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	case "markdown", "html":
		return ".zip", "application/zip"
	default:
		return "", ""
	}
}

func writeConvertedDownload(w http.ResponseWriter, r *http.Request, result savedConversion, contentType string) {
	setDownloadHeaders(w, result.DownloadName, contentType, true)
	http.ServeContent(w, r, result.DownloadName, time.Time{}, bytes.NewReader(result.Data))
}

func conversionJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
