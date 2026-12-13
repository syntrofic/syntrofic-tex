package notifications

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/objectid"
)

func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /notifications", s.requireUser(s.listHTTP))
	mux.HandleFunc("GET /notifications/{notificationID}", s.requireUser(s.getHTTP))
	mux.HandleFunc("DELETE /notifications/{notificationID}", s.requireUser(s.dismissHTTP))
	mux.HandleFunc("GET /notifications/preferences/project/{projectID}", s.requireUser(s.getProjectPrefsHTTP))
	mux.HandleFunc("POST /notifications/preferences/project/{projectID}", s.requireUser(s.saveProjectPrefsHTTP))
}

func (s *Service) requireUser(handle func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		userID, ok := auth.UserID(r.Context())
		if !ok || !objectid.Valid(userID) {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}
		handle(w, r, userID)
	}
}

func (s *Service) listHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	items, err := s.List(r.Context(), userID)
	if err != nil {
		http.Error(w, "notifications unavailable", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, items)
}

func (s *Service) getHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	item, err := s.Get(r.Context(), userID, r.PathValue("notificationID"))
	if errors.Is(err, ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "notifications unavailable", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, item)
}

func (s *Service) dismissHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	if err := s.Dismiss(r.Context(), userID, r.PathValue("notificationID")); err != nil {
		http.Error(w, "notifications unavailable", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Service) getProjectPrefsHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	prefs, err := s.ProjectPreferences(r.Context(), userID, r.PathValue("projectID"))
	if errors.Is(err, ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "notification preferences unavailable", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, prefs)
}

func (s *Service) saveProjectPrefsHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	var body map[string]bool
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	if err := decoder.Decode(&body); err != nil || decoder.Decode(new(any)) != io.EOF || len(body) == 0 {
		http.Error(w, "invalid notification preferences", http.StatusBadRequest)
		return
	}
	err := s.SaveProjectPreferences(r.Context(), userID, r.PathValue("projectID"), body)
	switch {
	case errors.Is(err, ErrNotFound):
		http.NotFound(w, r)
	case errors.Is(err, ErrInvalid):
		http.Error(w, "invalid notification preferences", http.StatusBadRequest)
	case err != nil:
		http.Error(w, "notification preferences unavailable", http.StatusServiceUnavailable)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func writeJSON(w http.ResponseWriter, body any) {
	_ = httpapp.WriteJSON(w, http.StatusOK, body)
}
