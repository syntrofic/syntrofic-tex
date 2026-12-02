package webpages

import (
	"context"
	"errors"
	"net/http"

	"github.com/syntrofic/syntrofic-tex/backend/internal/preferences"
)

type preferenceLoader func(context.Context, string) (preferences.State, error)

// RegisterPreferences connects the authenticated account's preferences to
// every product page and installs the upstream account settings page.
func (s *Service) RegisterPreferences(mux *http.ServeMux, load preferenceLoader) error {
	if load == nil {
		return errors.New("account settings require a preference loader")
	}
	settings, err := loadTemplate(s.artifacts, "settings.gohtml", pageData{})
	if err != nil {
		return err
	}
	s.preferences = load
	mux.HandleFunc("GET /user/settings", func(w http.ResponseWriter, r *http.Request) {
		page, ok := s.sessionPage(w, r)
		if ok && s.addDropboxSettings(w, r, &page) {
			renderPage(w, settings, page, page, false)
		}
	})
	return nil
}
