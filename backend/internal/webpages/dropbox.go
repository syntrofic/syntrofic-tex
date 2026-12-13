package webpages

import (
	"context"
	"net/http"
)

// DropboxFlash conveys a one-time OAuth completion banner to the project list page.
type DropboxFlash struct {
	Key     string
	Detail  string
	Success bool
}

type dropboxFlashLoader func(context.Context, string) (DropboxFlash, error)

func (s *Service) addDropboxSettings(w http.ResponseWriter, r *http.Request, page *pageData) bool {
	if s.dropboxFlash == nil || r.URL.Query().Get("oauth-complete") != "dropbox" {
		return true
	}
	flash, err := s.dropboxFlash(r.Context(), page.User.ID)
	if err != nil {
		http.Error(w, "Dropbox settings are unavailable", http.StatusServiceUnavailable)
		return false
	}
	page.DropboxFlash = flash
	return true
}
