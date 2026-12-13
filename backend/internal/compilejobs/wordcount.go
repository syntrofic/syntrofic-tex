package compilejobs

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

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
	result, err := s.ProjectWordCount(r.Context(), userID, projectID, file)
	if errors.Is(err, errLargeInput) {
		http.Error(w, "Project sources exceed word count size limit", http.StatusRequestEntityTooLarge)
		return
	}
	if errors.Is(err, projects.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Count WordCount `json:"texcount"`
	}{Count: result})
}
