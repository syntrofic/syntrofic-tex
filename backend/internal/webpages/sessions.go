package webpages

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
)

type sessionsPageData struct {
	pageData
	CurrentSession string
	OtherSessions  []string
}

// RegisterAccountSessions connects the original sessions view to the
// application sessions issued after OIDC sign-in.
func (s *Service) RegisterAccountSessions(mux *http.ServeMux, identity *auth.Service) error {
	if identity == nil {
		return errors.New("account sessions require an identity service")
	}
	sessions, err := loadTemplate(s.artifacts, "sessions.gohtml", sessionsPageData{})
	if err != nil {
		return err
	}
	empty, err := loadTemplate(s.artifacts, "sessions-empty.gohtml", sessionsPageData{})
	if err != nil {
		return err
	}
	mux.HandleFunc("GET /user/sessions", func(w http.ResponseWriter, r *http.Request) {
		page, ok := s.sessionPage(w, r)
		if !ok {
			return
		}
		state, err := identity.ListBrowserSessions(r)
		if respondSessionError(w, err) {
			return
		}
		data := sessionsPageData{pageData: page, CurrentSession: formatSessionTime(state.Current)}
		for _, other := range state.Others {
			data.OtherSessions = append(data.OtherSessions, formatSessionTime(other))
		}
		if len(data.OtherSessions) == 0 {
			renderPage(w, empty, page, data, false)
			return
		}
		renderPage(w, sessions, page, data, false)
	})
	mux.HandleFunc("POST /user/sessions/clear", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		if !respondSessionError(w, identity.ClearOtherBrowserSessions(r)) {
			w.WriteHeader(http.StatusCreated)
		}
	})
	return nil
}

func formatSessionTime(value time.Time) string {
	value = value.UTC()
	day := value.Day()
	suffix := "th"
	if day < 11 || day > 13 {
		switch day % 10 {
		case 1:
			suffix = "st"
		case 2:
			suffix = "nd"
		case 3:
			suffix = "rd"
		}
	}
	return fmt.Sprintf("%d%s %s", day, suffix, value.Format("Jan 2006, 3:04 pm"))
}

func respondSessionError(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, auth.ErrNoActiveSession) {
		http.Error(w, "authentication required", http.StatusUnauthorized)
	} else {
		http.Error(w, "Account sessions are unavailable", http.StatusServiceUnavailable)
	}
	return true
}
