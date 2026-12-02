package webpages

import (
	"context"
	"net/http"

	"github.com/syntrofic/syntrofic-tex/backend/internal/dropboxsync"
)

type dropboxFlashLoader func(context.Context, string) (dropboxsync.Flash, error)

func (s *Service) SetDropboxSettings(appName string, takeFlash dropboxFlashLoader) {
	s.dropboxAppName = appName
	s.dropboxFlash = takeFlash
}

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
