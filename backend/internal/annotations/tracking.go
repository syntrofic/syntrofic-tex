package annotations

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/Deln0r/ygo/persist"
	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/tracked"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

// SetTrackedChanges shares ordered socket publication with the document store.
func (s *Service) SetTrackedChanges(documents *collaboration.Store, lock func(string) func(),
	publish func(context.Context, string, string, string, collaboration.CommitResult),
) {
	s.documents = documents
	s.lockEvents = lock
	s.publishChanges = publish
}

func (s *Service) HasTrackedChanges() bool {
	return s.documents != nil
}

func (s *Service) TrackSettings(ctx context.Context, project string) (map[string]bool, error) {
	return tracked.Settings(ctx, s.db, project)
}

func (s *Service) withProjectEvents(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, signedIn := auth.UserID(r.Context()); !signedIn || !kernel.ValidObjectID(r.PathValue("projectID")) || s.lockEvents == nil {
			next(w, r)
			return
		}
		unlock := s.lockEvents(r.PathValue("projectID"))
		defer unlock()
		next(w, r)
	}
}

func canTrackEdit(role string) bool {
	return role == "owner" || role == "readAndWrite"
}

func readTrackJSON(w http.ResponseWriter, r *http.Request, input any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 96<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(input); err != nil || decoder.Decode(new(any)) != io.EOF {
		return projects.ErrInvalid
	}
	return nil
}

func (s *Service) setTrackChanges(w http.ResponseWriter, r *http.Request, tx *sql.Tx, caller access) error {
	if !canTrackEdit(caller.role) {
		return projects.ErrForbidden
	}
	var input struct {
		Members map[string]bool `json:"on_for"`
		Guests  *bool           `json:"on_for_guests"`
	}
	if err := readTrackJSON(w, r, &input); err != nil {
		return err
	}
	for member := range input.Members {
		if !kernel.ValidObjectID(member) {
			return projects.ErrInvalid
		}
	}
	ctx := r.Context()
	features, err := accountfeatures.ForProject(ctx, tx, caller.project, 0)
	if err != nil {
		return missing(err)
	}
	if !features.TrackChanges {
		current, err := tracked.Settings(ctx, tx, caller.project)
		if err != nil {
			return err
		}
		for member, enabled := range input.Members {
			if enabled && !current[member] {
				return projects.ErrForbidden
			}
		}
		if input.Guests != nil && *input.Guests && !current["__guests__"] {
			return projects.ErrForbidden
		}
	}
	settings, err := tracked.SetSettings(ctx, tx, caller.project, input.Members, input.Guests)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.emit(r.Context(), caller.project, "toggle-track-changes", settings)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Service) resolveChanges(reject bool) handler {
	return func(w http.ResponseWriter, r *http.Request, authTx *sql.Tx, caller access) error {
		if !canTrackEdit(caller.role) {
			return projects.ErrForbidden
		}
		var input struct {
			IDs []string `json:"change_ids"`
		}
		if err := readTrackJSON(w, r, &input); err != nil {
			return err
		}
		for _, id := range input.IDs {
			if !kernel.ValidObjectID(id) {
				return projects.ErrInvalid
			}
		}
		// ResolveChanges checks the role again under the document's write lock.
		// Release the read transaction so the write can reuse its connection.
		_ = authTx.Rollback()
		if err := s.applyTrackedChanges(r.Context(), caller, r.PathValue("documentID"), input.IDs, reject); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
}

func (s *Service) applyTrackedChanges(ctx context.Context, caller access, document string, ids []string, reject bool) error {
	result, err := s.documents.ResolveChanges(ctx, collaboration.Name(caller.project, document), caller.user, ids, reject)
	if errors.Is(err, persist.ErrUnknownDocument) {
		return projects.ErrNotFound
	}
	if err != nil {
		return err
	}
	if result.TrackedChanged && s.publishChanges != nil {
		s.publishChanges(ctx, caller.project, document, caller.user, result)
	}
	s.emit(ctx, caller.project, "accept-changes", document, ids)
	return nil
}

func readTrackedDocuments(ctx context.Context, tx *sql.Tx, project string, documents map[string]struct{}) error {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT document_id FROM syntrofic_tex.review_changes WHERE project_id = $1`, project)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		documents[id] = struct{}{}
	}
	return rows.Err()
}
