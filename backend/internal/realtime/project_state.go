package realtime

import (
	"errors"
	"net/http"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func (s *Service) registerProjectState(mux *http.ServeMux) {
	mux.HandleFunc("POST /project/{projectID}/flush", s.flush)
}

func (s *Service) flush(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.ProjectUserID(r.Context(), r.PathValue("projectID"))
	if !ok {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	if _, err := s.projects.OpenProject(r.Context(), user, r.PathValue("projectID")); err != nil {
		projectError(w, r, err)
		return
	}
	// Accepted edits are committed before acknowledgement.
	w.WriteHeader(http.StatusNoContent)
}

func projectError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, projects.ErrNotFound) || errors.Is(err, projects.ErrForbidden) || errors.Is(err, projects.ErrInvalid) {
		http.NotFound(w, r)
	} else {
		http.Error(w, "project state is unavailable", http.StatusServiceUnavailable)
	}
}
