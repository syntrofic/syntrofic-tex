package admin

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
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
	if !localID.MatchString(projectID) || !localID.MatchString(documentID) {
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
	if s.config.Projects == nil || !localID.MatchString(projectID) {
		return "", ErrNotFound
	}
	operation := "project-restored"
	if deleted {
		operation = "project-deleted"
	}
	name, err := s.config.Projects.AdminSetProjectDeleted(ctx, actor.ID, projectID, deleted, func(tx *sql.Tx) error {
		return auditAction(ctx, tx, actor, "project", projectID, operation, nil)
	})
	if errors.Is(err, projects.ErrNotFound) {
		err = ErrNotFound
	}
	return name, err
}
