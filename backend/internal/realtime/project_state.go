package realtime

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func (s *Service) flush(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authorizedProject(w, r); !ok {
		return
	}
	// Accepted edits are committed before acknowledgement. There is no
	// project write-behind queue left to drain on behalf of the editor.
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) authorizedProject(w http.ResponseWriter, r *http.Request) (projects.ProjectView, bool) {
	user, ok := auth.UserID(r.Context())
	if !ok {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return projects.ProjectView{}, false
	}
	project, err := s.projects.OpenProject(r.Context(), user, r.PathValue("projectID"))
	if err != nil {
		projectError(w, r, err)
		return projects.ProjectView{}, false
	}
	return project, true
}

func (s *Service) readSnapshot(w http.ResponseWriter, r *http.Request) (projects.Snapshot, bool) {
	user, ok := auth.UserID(r.Context())
	if !ok {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return projects.Snapshot{}, false
	}
	snapshot, err := s.projects.Snapshot(r.Context(), user, r.PathValue("projectID"))
	if err != nil {
		projectError(w, r, err)
		return projects.Snapshot{}, false
	}
	return snapshot, true
}

func projectError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, projects.ErrNotFound) || errors.Is(err, projects.ErrForbidden) || errors.Is(err, projects.ErrInvalid) {
		http.NotFound(w, r)
	} else {
		http.Error(w, "project state is unavailable", http.StatusServiceUnavailable)
	}
}

func (s *Service) latest(w http.ResponseWriter, r *http.Request) {
	snapshot, ok := s.readSnapshot(w, r)
	if !ok {
		return
	}
	files := make(map[string]any, len(snapshot.Files))
	for _, file := range snapshot.Files {
		if file.Kind == "doc" {
			files[file.Path] = map[string]any{"content": string(file.Content)}
		} else {
			files[file.Path] = map[string]any{"hash": projects.GitBlobHash(file.Content), "byteLength": len(file.Content)}
		}
	}
	replyJSON(w, map[string]any{"chunk": map[string]any{
		"startVersion": snapshot.Revision,
		"history": map[string]any{
			"snapshot": map[string]any{"files": files},
			"changes":  []any{},
		},
	}})
}

func (s *Service) authors(w http.ResponseWriter, r *http.Request) {
	project, ok := s.authorizedProject(w, r)
	if !ok {
		return
	}
	users := make([]map[string]string, 0, len(project.Members)+1)
	seen := make(map[string]bool, len(project.Members)+1)
	for _, author := range append([]projects.EditorUser{project.Owner}, project.Members...) {
		if author.ID == "" || seen[author.ID] {
			continue
		}
		seen[author.ID] = true
		users = append(users, map[string]string{
			"id": author.ID, "email": author.Email, "first_name": author.FirstName, "last_name": author.LastName,
		})
	}
	replyJSON(w, users)
}

func (s *Service) blob(w http.ResponseWriter, r *http.Request) {
	snapshot, ok := s.readSnapshot(w, r)
	if !ok {
		return
	}
	hash := r.PathValue("hash")
	for _, file := range snapshot.Files {
		if projects.GitBlobHash(file.Content) == hash {
			w.Header().Set("Cache-Control", "private, no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Content-Type", "application/octet-stream")
			http.ServeContent(w, r, path.Base(file.Path), time.Time{}, bytes.NewReader(file.Content))
			return
		}
	}
	http.NotFound(w, r)
}

func replyJSON(w http.ResponseWriter, response any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, no-store")
	_ = json.NewEncoder(w).Encode(response)
}
