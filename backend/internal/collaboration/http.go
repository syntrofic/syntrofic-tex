package collaboration

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/Deln0r/ygo/persist"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

const maxRequestUpdate = 8 << 20

type UpdatePublisher func(ctx context.Context, projectID, documentID, author string, result CommitResult)

func Register(mux *http.ServeMux, store *Store, projectService *projects.Service, userID func(*http.Request) (string, bool), publish ...UpdatePublisher) {
	const route = " /api/project/{projectID}/doc/{documentID}/collaboration"
	mux.HandleFunc("GET"+route, func(w http.ResponseWriter, r *http.Request) {
		name, _, ok := prepareDocument(w, r, store, projectService, userID, false)
		if !ok {
			return
		}
		updates, err := store.GetUpdates(r.Context(), name)
		if err != nil {
			http.Error(w, "document state is unavailable", http.StatusServiceUnavailable)
			return
		}
		state, err := persist.MergeUpdates(updates)
		if err != nil {
			http.Error(w, "document state is unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(state)
	})
	mux.HandleFunc("POST"+route, func(w http.ResponseWriter, r *http.Request) {
		name, user, ok := prepareDocument(w, r, store, projectService, userID, true)
		if !ok {
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestUpdate)
		update, err := io.ReadAll(r.Body)
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(w, "document update is too large", http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, "invalid request body", http.StatusBadRequest)
			}
			return
		}
		projectID, documentID := r.PathValue("projectID"), r.PathValue("documentID")
		unlock := projectService.LockProjectEvents(projectID)
		defer unlock()
		result, err := store.CommitUpdate(r.Context(), name, user, update)
		switch {
		case errors.Is(err, errCannotEdit):
			http.Error(w, "cannot edit this document", http.StatusForbidden)
		case errors.Is(err, errUnusableUpdate):
			http.Error(w, "document update needs a fresh state", http.StatusConflict)
		case errors.Is(err, persist.ErrUnknownDocument):
			http.NotFound(w, r)
		case err != nil:
			http.Error(w, "document update was not saved", http.StatusServiceUnavailable)
		default:
			if result.Changed || result.TrackedChanged || len(result.Update) > 0 {
				for _, fn := range publish {
					if fn != nil {
						fn(r.Context(), projectID, documentID, user, result)
					}
				}
			}
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Document-Sequence", strconv.FormatInt(result.Sequence, 10))
			w.WriteHeader(http.StatusNoContent)
		}
	})
}

func prepareDocument(w http.ResponseWriter, r *http.Request, store *Store, projectService *projects.Service,
	userID func(*http.Request) (string, bool), write bool,
) (name, user string, ok bool) {
	user, ok = userID(r)
	if !ok {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return "", "", false
	}
	projectID, documentID := r.PathValue("projectID"), r.PathValue("documentID")
	document, err := projectService.ReadDocument(r.Context(), user, projectID, documentID)
	if err != nil {
		if errors.Is(err, projects.ErrForbidden) || errors.Is(err, projects.ErrNotFound) || errors.Is(err, projects.ErrInvalid) {
			http.NotFound(w, r)
		} else {
			http.Error(w, "document state is unavailable", http.StatusServiceUnavailable)
		}
		return "", "", false
	}

	if write && document.Role != "owner" && document.Role != "readAndWrite" && document.Role != "review" {
		http.Error(w, "cannot edit this document", http.StatusForbidden)
		return "", "", false
	}
	name = Name(projectID, documentID)
	if err := store.Seed(r.Context(), name); err != nil {
		http.Error(w, "document state is unavailable", http.StatusServiceUnavailable)
		return "", "", false
	}
	return name, user, true
}
