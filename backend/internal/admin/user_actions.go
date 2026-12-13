package admin

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/workbench"
)

type AIUsage struct {
	Used  int64  `json:"used"`
	Limit *int64 `json:"limit"`
}

func (s *Service) aiUsage(ctx context.Context, id string) (AIUsage, error) {
	if err := s.queryUser(ctx, id); err != nil {
		return AIUsage{}, err
	}
	period, start, limit := s.config.Workbench.CurrentQuotaWindow(time.Now())
	used, err := workbench.ReadUserUsage(ctx, s.db, id, period, start)
	return AIUsage{Used: used, Limit: limit}, err
}

func (s *Service) changeUser(ctx context.Context, id string, mutate func(tx *sql.Tx) error) error {
	if !kernel.ValidObjectID(id) {
		return ErrNotFound
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Sign-in and clearing the account's own sessions also take this lock.
	if _, err := iam.LockNonGuestAccountTx(ctx, tx, id); err != nil {
		return missingRecord(err)
	}
	if err := mutate(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) resetAIUsage(ctx context.Context, actor iam.User, id string) (AIUsage, error) {
	if actor.ID == id {
		return AIUsage{}, errOwnAI
	}
	period, start, limit := s.config.Workbench.CurrentQuotaWindow(time.Now())
	err := s.changeUser(ctx, id, func(tx *sql.Tx) error {
		if err := workbench.ResetUserUsageTx(ctx, tx, id, period, start); err != nil {
			return err
		}
		return auditAction(ctx, tx, actor, "user", id, "reset-ai-usage", nil)
	})
	return AIUsage{Limit: limit}, err
}

type aiSetting struct {
	Enabled bool `json:"enabled"`
}

func updateAI(ctx context.Context, tx *sql.Tx, actor iam.User, id string, enabled bool) error {
	changed, err := workbench.SetUserAccessTx(ctx, tx, id, enabled)
	if err != nil || !changed {
		return err
	}
	return auditAction(ctx, tx, actor, "user", id, "change-ai-features", map[string]any{"enabled": enabled})
}

func (s *Service) clearSessions(ctx context.Context, actor iam.User, id string) ([]BrowserSession, error) {
	var preserve []byte
	if actor.ID == id {
		preserve = iam.BrowserSessionHash(ctx)
		if len(preserve) == 0 {
			return nil, ErrUnauthorized
		}
	}
	var current []BrowserSession
	err := s.changeUser(ctx, id, func(tx *sql.Tx) error {
		revoked, remaining, err := iam.AdminClearUserSessionsTx(ctx, tx, id, preserve)
		if errors.Is(err, iam.ErrSessionUnauthorized) {
			return ErrUnauthorized
		}
		if err != nil {
			return err
		}
		current = remaining
		return auditAction(ctx, tx, actor, "user", id, "clear-sessions", map[string]any{"sessions": revoked})
	})
	return current, err
}

func (s *Service) transferProjectsHTTP(w http.ResponseWriter, r *http.Request, actor iam.User) (any, error) {
	if s.config.Projects == nil {
		return nil, ErrNotFound
	}
	var body struct {
		ToUserID string `json:"toUserId"`
	}
	if err := httpapp.ReadJSON(w, r, 4096, &body); err != nil || !kernel.ValidObjectID(body.ToUserID) {
		return nil, errBadRequest
	}
	fromUserID := r.PathValue("userId")
	if !kernel.ValidObjectID(fromUserID) || fromUserID == body.ToUserID {
		return nil, errBadRequest
	}
	ctx := r.Context()
	count, err := s.config.Projects.AdminTransferAllProjects(ctx, fromUserID, body.ToUserID, func(tx *sql.Tx, projectIDs []string) error {
		return auditAction(ctx, tx, actor, "user", fromUserID, "transfer-projects", map[string]any{
			"toUserId": body.ToUserID, "projectCount": len(projectIDs), "projectIds": projectIDs,
		})
	})
	if err != nil {
		return nil, mapProjectError(err)
	}
	return map[string]int{"projectCount": count}, nil
}
