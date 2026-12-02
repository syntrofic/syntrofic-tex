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

// ReceiveProjectUpload reads the upstream Uppy single-file request.
func ReceiveProjectUpload(w http.ResponseWriter, r *http.Request) (multipart.File, int64, string, error) {
	part, err := receiveUploadPart(w, r)
	if err != nil {
		return nil, 0, "", err
	}
	name := r.MultipartForm.Value["name"]
	if len(name) != 1 || name[0] == "" {
		return nil, 0, "", ErrInvalid
	}
	file, err := part.Open()
	return file, part.Size, name[0], err
}

func receiveUploadPart(w http.ResponseWriter, r *http.Request) (*multipart.FileHeader, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxArchiveBytes+(1<<20))
	if err := r.ParseMultipartForm(512 << 10); err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			return nil, ErrUploadTooLarge
		}
		return nil, ErrInvalid
	}
	files := r.MultipartForm.File["qqfile"]
	if len(files) != 1 {
		return nil, ErrInvalid
	}
	if files[0].Size > maxArchiveBytes {
		return nil, ErrUploadTooLarge
	}
	return files[0], nil
}

func (s *Service) uploadZIP(w http.ResponseWriter, r *http.Request, userID string) error {
	f, size, name, err := ReceiveProjectUpload(w, r)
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
	case errors.Is(err, ErrUploadTooLarge):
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
