package iam

import (
	"context"
	"database/sql"
	"errors"

	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

// GuestIssuer identifies synthetic per-project anonymous guest users.
const GuestIssuer = "syntrofic:project-guest"

// UserProfile is the public identity projection stored in syntrofic_tex.users.
type UserProfile struct {
	ID        string `json:"_id"`
	Email     string `json:"email"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
}

// LockActiveUserTx takes a FOR UPDATE row lock on an unsuspended user in tx,
// returning ErrSuspended when the row is suspended or sql.ErrNoRows when missing.
func LockActiveUserTx(ctx context.Context, tx *sql.Tx, userID string) error {
	var suspended bool
	err := tx.QueryRowContext(ctx, `SELECT suspended FROM syntrofic_tex.users WHERE id=$1 FOR UPDATE`, userID).Scan(&suspended)
	if err != nil {
		return err
	}
	if suspended {
		return ErrSuspended
	}
	return nil
}

// IsGuestUser reports whether userID is a synthetic project-guest account.
func IsGuestUser(ctx context.Context, q postgres.DBTX, userID string) (bool, error) {
	var guest bool
	err := q.QueryRowContext(ctx, `SELECT issuer = $2 FROM syntrofic_tex.users WHERE id = $1`, userID, GuestIssuer).Scan(&guest)
	return guest, err
}

// LockUserExistsTx takes a FOR UPDATE row lock on userID regardless of suspension.
func LockUserExistsTx(ctx context.Context, tx *sql.Tx, userID string) error {
	var id string
	return tx.QueryRowContext(ctx, `SELECT id FROM syntrofic_tex.users WHERE id=$1 FOR UPDATE`, userID).Scan(&id)
}

// LookupProfiles loads profiles for userIDs keyed by user ID.
func LookupProfiles(ctx context.Context, q postgres.DBTX, userIDs []string) (map[string]UserProfile, error) {
	result := make(map[string]UserProfile, len(userIDs))
	if len(userIDs) == 0 {
		return result, nil
	}
	rows, err := q.QueryContext(ctx, `
		SELECT id, email, first_name, last_name
		  FROM syntrofic_tex.users
		 WHERE id = ANY($1::text[])`, userIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p UserProfile
		if err := rows.Scan(&p.ID, &p.Email, &p.FirstName, &p.LastName); err != nil {
			return nil, err
		}
		result[p.ID] = p
	}
	return result, rows.Err()
}

// CredentialRevoker clears integration credentials in the same transaction as
// user suspension or feature disabling.
type CredentialRevoker func(ctx context.Context, tx *sql.Tx, userID string, patch FeatureOverrides, fullSuspend bool) error

// RegisterCredentialRevoker registers a transactional hook run on SuspendUserTx
// or UpdateUserFeaturesTx.
func (s *Service) RegisterCredentialRevoker(fn CredentialRevoker) {
	if s != nil && fn != nil {
		s.revokers = append(s.revokers, fn)
	}
}

// SuspendUserTx updates users.suspended, clears local sessions, and triggers
// registered external credential revokers inside tx when the flag changes.
func (s *Service) SuspendUserTx(ctx context.Context, tx *sql.Tx, userID string, suspended bool) (bool, error) {
	var previous bool
	if err := tx.QueryRowContext(ctx, `SELECT suspended FROM syntrofic_tex.users WHERE id=$1 FOR UPDATE`, userID).Scan(&previous); err != nil {
		return false, err
	}
	if previous == suspended {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE syntrofic_tex.users SET suspended=$2, updated_at=CURRENT_TIMESTAMP WHERE id=$1`, userID, suspended); err != nil {
		return false, err
	}
	if suspended {
		if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.sessions WHERE user_id=$1`, userID); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.git_access_tokens WHERE user_id=$1`, userID); err != nil {
			return false, err
		}
		for _, revoke := range s.revokers {
			if err := revoke(ctx, tx, userID, FeatureOverrides{}, true); err != nil {
				return false, err
			}
		}
	}
	return true, nil
}

// ErrUserNotFound indicates an absent user row.
var ErrUserNotFound = errors.New("user not found")
