package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/objectid"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func (s *Service) deleteProjectHTTP(_ http.ResponseWriter, r *http.Request, actor auth.User) (any, error) {
	_, err := s.setProjectDeleted(r.Context(), actor, r.PathValue("projectId"), true)
	return nil, err
}

func (s *Service) restoreProjectHTTP(_ http.ResponseWriter, r *http.Request, actor auth.User) (any, error) {
	name, err := s.setProjectDeleted(r.Context(), actor, r.PathValue("projectId"), false)
	return map[string]string{"name": name}, err
}

func (s *Service) purgeProjectHTTP(_ http.ResponseWriter, r *http.Request, actor auth.User) (any, error) {
	projectID := r.PathValue("projectId")
	ctx := r.Context()
	err := s.config.Projects.AdminPurgeProject(ctx, projectID, func(tx *sql.Tx, name string) error {
		return auditAction(ctx, tx, actor, "user", actor.ID, "purge-deleted-project", map[string]string{
			"projectId": projectID, "name": name,
		})
	})
	if errors.Is(err, projects.ErrNotFound) {
		err = ErrNotFound
	}
	return nil, err
}

func (s *Service) restoreDocumentHTTP(_ http.ResponseWriter, r *http.Request, actor auth.User) (any, error) {
	projectID, documentID := r.PathValue("projectId"), r.PathValue("docId")
	if !objectid.Valid(projectID) || !objectid.Valid(documentID) {
		return nil, ErrNotFound
	}
	defer s.config.Projects.LockProjectEvents(projectID)()
	ctx := r.Context()
	document, err := s.config.History.RestoreDeletedDocument(ctx, projectID, documentID, actor.ID,
		func(tx *sql.Tx, originalName, restoredName string) error {
			return auditAction(ctx, tx, actor, "project", projectID, "restore-deleted-doc", map[string]string{
				"docId": documentID, "name": originalName, "restoredAs": restoredName,
			})
		})
	if errors.Is(err, projects.ErrNotFound) {
		err = ErrNotFound
	}
	return document, err
}

func (s *Service) setProjectDeleted(ctx context.Context, actor auth.User, projectID string, deleted bool) (string, error) {
	if s.config.Projects == nil || !objectid.Valid(projectID) {
		return "", ErrNotFound
	}
	operation := "project-restored"
	if deleted {
		operation = "project-deleted"
	}
	name, err := s.config.Projects.AdminSetProjectDeleted(ctx, actor.ID, projectID, deleted, func(tx *sql.Tx) error {
		return auditAction(ctx, tx, actor, "project", projectID, operation, nil)
	})
	return name, mapProjectError(err)
}

func (s *Service) transferProjectOwnershipHTTP(w http.ResponseWriter, r *http.Request, actor auth.User) (any, error) {
	if !s.config.AllowOpenAnyProject || s.config.Projects == nil {
		return nil, ErrNotFound
	}
	var body struct {
		UserID   string `json:"user_id"`
		ToUserID string `json:"toUserId"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	if err := decoder.Decode(&body); err != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errBadRequest
	}
	toUserID := body.ToUserID
	if toUserID == "" {
		toUserID = body.UserID
	}
	if !objectid.Valid(toUserID) {
		return nil, errBadRequest
	}
	projectID := r.PathValue("projectId")
	ctx := r.Context()
	err := s.config.Projects.AdminTransferProject(ctx, projectID, toUserID, func(tx *sql.Tx, previousOwner string) error {
		return auditAction(ctx, tx, actor, "project", projectID, "transfer-project", map[string]string{
			"fromUserId": previousOwner, "toUserId": toUserID,
		})
	})
	return nil, mapProjectError(err)
}

func (s *Service) downloadProjectZIPHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	actor, err := s.requireAdmin(r.Context())
	if err != nil {
		writeAdminError(w, err)
		return
	}
	if !s.config.AllowOpenAnyProject || s.config.Projects == nil {
		writeAdminError(w, ErrNotFound)
		return
	}
	projectID := r.PathValue("projectId")
	filename, data, err := s.config.Projects.AdminDownloadZip(r.Context(), projectID)
	if err != nil {
		writeAdminError(w, mapProjectError(err))
		return
	}
	ip := auth.ClientIPFromContext(r.Context())
	if ip == "" {
		ip = auth.ClientIP(r)
	}
	if err := postgres.RecordAudit(r.Context(), s.db, "project", projectID, "admin-download-project-zip", actor.ID, actor.Email, ip, nil); err != nil {
		writeAdminError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	_, _ = w.Write(data)
}

func mapProjectError(err error) error {
	switch {
	case errors.Is(err, projects.ErrNotFound):
		return ErrNotFound
	case errors.Is(err, projects.ErrInvalid):
		return errBadRequest
	case errors.Is(err, projects.ErrForbidden):
		return ErrForbidden
	default:
		return err
	}
}
