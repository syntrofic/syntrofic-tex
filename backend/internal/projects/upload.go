package projects

import (
	"errors"
	"mime/multipart"
	"net/http"
)

type uploadResult struct {
	Success   bool   `json:"success"`
	ProjectID string `json:"project_id,omitempty"`
	Error     string `json:"error,omitempty"`
}

func receiveUpload(w http.ResponseWriter, r *http.Request) (multipart.File, int64, string, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxArchiveBytes+(1<<20))
	if err := r.ParseMultipartForm(512 << 10); err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			return nil, 0, "", errUploadTooLarge
		}
		return nil, 0, "", ErrInvalid
	}
	files := r.MultipartForm.File["qqfile"]
	if len(files) != 1 {
		return nil, 0, "", ErrInvalid
	}
	if files[0].Size > maxArchiveBytes {
		return nil, 0, "", errUploadTooLarge
	}
	name := r.MultipartForm.Value["name"]
	if len(name) != 1 || name[0] == "" {
		return nil, 0, "", ErrInvalid
	}
	file, err := files[0].Open()
	return file, files[0].Size, name[0], err
}

func (s *Service) uploadZIP(w http.ResponseWriter, r *http.Request, userID string) error {
	f, size, name, err := receiveUpload(w, r)
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	if err != nil {
		writeUploadError(w, err)
		return nil
	}
	defer f.Close()
	projectID, err := s.ImportZIP(r.Context(), userID, name, f, size)
	if err != nil {
		writeUploadError(w, err)
		return nil
	}
	return writeJSON(w, uploadResult{Success: true, ProjectID: projectID})
}

func writeUploadError(w http.ResponseWriter, err error) {
	status, message := http.StatusInternalServerError, "Upload failed"
	switch {
	case errors.Is(err, errInvalidZIP), errors.Is(err, errEmptyZIP), errors.Is(err, errZIPTooLarge), errors.Is(err, errImageRejected):
		status, message = http.StatusUnprocessableEntity, err.Error()
	case errors.Is(err, ErrInvalid):
		status, message = http.StatusBadRequest, "Invalid upload"
	case errors.Is(err, errUploadTooLarge):
		status, message = http.StatusRequestEntityTooLarge, err.Error()
	case errors.Is(err, ErrImageStoreUnavailable):
		status, message = http.StatusServiceUnavailable, err.Error()
	case errors.Is(err, ErrForbidden):
		status, message = http.StatusForbidden, http.StatusText(http.StatusForbidden)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = writeJSON(w, uploadResult{Error: message})
}
