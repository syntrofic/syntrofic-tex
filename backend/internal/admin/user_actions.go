package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/objectid"
)

type AIUsage struct {
	Used  int64  `json:"used"`
	Limit *int64 `json:"limit"`
}

func (s *Service) aiUsage(ctx context.Context, id string) (AIUsage, error) {
	period, start, limit := s.config.Workbench.CurrentQuotaWindow(time.Now())
	result := AIUsage{Limit: limit}
	err := s.db.QueryRowContext(ctx, `
		SELECT coalesce(usage.tokens,0)
		  FROM syntrofic_tex.users u LEFT JOIN syntrofic_tex.user_ai_usage usage
		    ON usage.user_id=u.id AND usage.period=$3 AND usage.starts_on=$4
		 WHERE u.id=$1 AND u.issuer<>$2`, id, guestIssuer, period, start.Format(time.DateOnly)).Scan(&result.Used)
	return result, missingRecord(err)
}

func (s *Service) changeUser(ctx context.Context, id string, mutate func(tx *sql.Tx) error) error {
	if !objectid.Valid(id) {
		return ErrNotFound
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Sign-in and clearing the account's own sessions also take this lock.
	var locked string
	err = tx.QueryRowContext(ctx, `SELECT id FROM syntrofic_tex.users WHERE id=$1 AND issuer<>$2 FOR UPDATE`, id, guestIssuer).Scan(&locked)
	if err != nil {
		return missingRecord(err)
	}
	if err := mutate(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) resetAIUsage(ctx context.Context, actor auth.User, id string) (AIUsage, error) {
	if actor.ID == id {
		return AIUsage{}, errOwnAI
	}
	period, start, limit := s.config.Workbench.CurrentQuotaWindow(time.Now())
	err := s.changeUser(ctx, id, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.user_ai_usage
			WHERE user_id=$1 AND period=$2 AND starts_on=$3`, id, period, start.Format(time.DateOnly)); err != nil {
			return err
		}
		return auditAction(ctx, tx, actor, "user", id, "reset-ai-usage", nil)
	})
	return AIUsage{Limit: limit}, err
}

type aiSetting struct {
	Enabled bool `json:"enabled"`
}

func updateAI(ctx context.Context, tx *sql.Tx, actor auth.User, id string, enabled bool) error {
	var previous bool
	if err := tx.QueryRowContext(ctx, `SELECT coalesce((SELECT enabled FROM syntrofic_tex.user_ai_access WHERE user_id=$1),true)`, id).Scan(&previous); err != nil {
		return err
	}
	if previous == enabled {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.user_ai_access(user_id,enabled)
		VALUES ($1,$2) ON CONFLICT (user_id) DO UPDATE SET enabled=excluded.enabled`, id, enabled); err != nil {
		return err
	}
	return auditAction(ctx, tx, actor, "user", id, "change-ai-features", map[string]any{"enabled": enabled})
}

func (s *Service) clearSessions(ctx context.Context, actor auth.User, id string) ([]BrowserSession, error) {
	var preserve []byte
	if actor.ID == id {
		preserve = auth.BrowserSessionHash(ctx)
		if len(preserve) == 0 {
			return nil, ErrUnauthorized
		}
	}
	var current []BrowserSession
	err := s.changeUser(ctx, id, func(tx *sql.Tx) error {
		if preserve != nil {
			var active bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM syntrofic_tex.sessions WHERE
				user_id=$1 AND token_hash=$2 AND expires_at>CURRENT_TIMESTAMP)`, id, preserve).Scan(&active); err != nil {
				return err
			}
			if !active {
				return ErrUnauthorized
			}
		}
		rows, err := tx.QueryContext(ctx, `
			DELETE FROM syntrofic_tex.sessions WHERE user_id=$1 AND ($2::bytea IS NULL OR token_hash<>$2)
			RETURNING coalesce(ip_address,''), created_at, expires_at > CURRENT_TIMESTAMP`, id, preserve)
		if err != nil {
			return err
		}
		defer rows.Close()
		revoked := []BrowserSession{}
		for rows.Next() {
			var session BrowserSession
			var active bool
			if err := rows.Scan(&session.IPAddress, &session.CreatedAt, &active); err != nil {
				return err
			}
			if active {
				revoked = append(revoked, session)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		current, err = userSessions(ctx, tx, id)
		if err != nil {
			return err
		}
		return auditAction(ctx, tx, actor, "user", id, "clear-sessions", map[string]any{"sessions": revoked})
	})
	return current, err
}

func (s *Service) transferProjectsHTTP(w http.ResponseWriter, r *http.Request, actor auth.User) (any, error) {
	if s.config.Projects == nil {
		return nil, ErrNotFound
	}
	var body struct {
		ToUserID string `json:"toUserId"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	if err := decoder.Decode(&body); err != nil || decoder.Decode(new(any)) != io.EOF || !objectid.Valid(body.ToUserID) {
		return nil, errBadRequest
	}
	fromUserID := r.PathValue("userId")
	if !objectid.Valid(fromUserID) || fromUserID == body.ToUserID {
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
