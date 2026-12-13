package compilejobs

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

var (
	validConversionID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

func (s *Service) RegisterDocumentConversions(mux *http.ServeMux) {
	handle := func(pattern string, handler func(http.ResponseWriter, *http.Request, string)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "private, no-store")
			userID, signedIn := auth.UserID(r.Context())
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
