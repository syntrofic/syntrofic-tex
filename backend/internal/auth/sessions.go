package auth

import (
	"database/sql"
	"errors"
	"net/http"
	"time"
)

var ErrNoActiveSession = errors.New("no active browser session")

type BrowserSessions struct {
	Current time.Time
	Others  []time.Time
}

// ListBrowserSessions lists only sessions issued by this application.
func (s *Service) ListBrowserSessions(r *http.Request) (BrowserSessions, error) {
	userID, ok := UserID(r.Context())
	token := s.readCookie(r, sessionCookie)
	if !ok || token == "" {
		return BrowserSessions{}, ErrNoActiveSession
	}
	rows, err := s.db.QueryContext(r.Context(), `
		SELECT created_at, token_hash = $2
		FROM syntrofic_tex.sessions
		WHERE user_id = $1 AND expires_at > CURRENT_TIMESTAMP
		ORDER BY created_at DESC`, userID, tokenHash(token))
	if err != nil {
		return BrowserSessions{}, err
	}
	defer rows.Close()
	var result BrowserSessions
	for rows.Next() {
		var created time.Time
		var current bool
		if err := rows.Scan(&created, &current); err != nil {
			return BrowserSessions{}, err
		}
		if current {
			result.Current = created
		} else {
			result.Others = append(result.Others, created)
		}
	}
	if err := rows.Err(); err != nil {
		return BrowserSessions{}, err
	}
	if result.Current.IsZero() {
		return BrowserSessions{}, ErrNoActiveSession
	}
	return result, nil
}

// ClearOtherBrowserSessions leaves the calling session and the identity
// provider's sessions in place. Lock the account before mutating sessions,
// as createSession does.
func (s *Service) ClearOtherBrowserSessions(r *http.Request) error {
	ctx := r.Context()
	userID, ok := UserID(ctx)
	token := s.readCookie(r, sessionCookie)
	if !ok || token == "" {
		return ErrNoActiveSession
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var locked string
	err = tx.QueryRowContext(ctx, `
		SELECT id FROM syntrofic_tex.users WHERE id = $1 FOR UPDATE`, userID).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNoActiveSession
	}
	if err != nil {
		return err
	}
	hash := tokenHash(token)
	var active bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
		    SELECT 1 FROM syntrofic_tex.sessions
		    WHERE user_id = $1 AND token_hash = $2 AND expires_at > CURRENT_TIMESTAMP
		)`, userID, hash).Scan(&active); err != nil {
		return err
	}
	if !active {
		return ErrNoActiveSession
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM syntrofic_tex.sessions WHERE user_id = $1 AND token_hash <> $2`, userID, hash); err != nil {
		return err
	}
	return tx.Commit()
}
