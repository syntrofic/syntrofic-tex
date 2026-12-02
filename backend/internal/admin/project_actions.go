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
