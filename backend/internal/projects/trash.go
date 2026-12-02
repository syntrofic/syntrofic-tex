package projects

import (
	"context"
	"database/sql"
	"net/http"
)

func (s *Service) deleteProjectHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	if err := s.deleteProject(r.Context(), userID, r.PathValue("projectID")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Service) deleteProject(ctx context.Context, userID, projectID string) error {
	defer s.lockTree(projectID)()
	err := s.modify(ctx, userID, projectID, func(role string) bool { return role == "owner" },
		func(tx *sql.Tx) error {
			return s.tombstoneProject(ctx, tx, userID, projectID)
		},
	)
	if err == nil {
		s.publishMembership(projectID, MembershipChange{Deleted: true})
	}
	return err
}

func (s *Service) tombstoneProject(ctx context.Context, tx *sql.Tx, actorID, projectID string) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE syntrofic_tex.projects SET deleted_at=CURRENT_TIMESTAMP, deleted_by=$2 WHERE id=$1`,
		projectID, actorID); err != nil {
		return err
	}
	// Personal tags disappear while source and history remain available for recovery.
	_, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_tag_members WHERE project_id=$1`, projectID)
	return err
}
