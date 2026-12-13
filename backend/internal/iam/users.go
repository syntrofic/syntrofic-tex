package iam

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

// GuestIssuer identifies synthetic per-project anonymous guest users.
const GuestIssuer = "syntrofic:project-guest"

// UserProfile is the public identity projection stored in syntrofic_tex.users.
type UserProfile struct {
	ID            string `json:"_id"`
	Email         string `json:"email"`
	FirstName     string `json:"first_name"`
	LastName      string `json:"last_name"`
	DisplayName   string `json:"-"`
	EmailVerified bool   `json:"-"`
	Suspended     bool   `json:"-"`
	Issuer        string `json:"-"`
}

// FullName returns "first last" when present, falling back to DisplayName.
func (p UserProfile) FullName() string {
	name := strings.TrimSpace(p.FirstName + " " + p.LastName)
	if name != "" {
		return name
	}
	return p.DisplayName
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

// UserExists reports whether userID exists in syntrofic_tex.users.
func UserExists(ctx context.Context, q postgres.DBTX, userID string) (bool, error) {
	var exists bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM syntrofic_tex.users WHERE id = $1)`, userID).Scan(&exists)
	return exists, err
}

// IsActiveUser reports whether userID exists and is not suspended.
func IsActiveUser(ctx context.Context, q postgres.DBTX, userID string) (bool, error) {
	var active bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM syntrofic_tex.users WHERE id = $1 AND NOT suspended)`, userID).Scan(&active)
	return active, err
}

// NonGuestUserExists reports whether userID exists and is not a guest account.
func NonGuestUserExists(ctx context.Context, q postgres.DBTX, userID string) (bool, error) {
	var exists bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM syntrofic_tex.users WHERE id=$1 AND issuer<>$2)`, userID, GuestIssuer).Scan(&exists)
	return exists, err
}

// LockUserExistsTx takes a FOR UPDATE row lock on userID regardless of suspension.
func LockUserExistsTx(ctx context.Context, tx *sql.Tx, userID string) error {
	var id string
	return tx.QueryRowContext(ctx, `SELECT id FROM syntrofic_tex.users WHERE id=$1 FOR UPDATE`, userID).Scan(&id)
}

// LockNonGuestAccountTx locks a non-guest user row FOR UPDATE and returns its profile.
func LockNonGuestAccountTx(ctx context.Context, tx *sql.Tx, userID string) (UserProfile, error) {
	var p UserProfile
	err := tx.QueryRowContext(ctx, `
		SELECT id, email, first_name, last_name, display_name, email_verified, suspended, issuer
		  FROM syntrofic_tex.users
		 WHERE id = $1 AND issuer <> $2 FOR UPDATE`, userID, GuestIssuer).
		Scan(&p.ID, &p.Email, &p.FirstName, &p.LastName, &p.DisplayName, &p.EmailVerified, &p.Suspended, &p.Issuer)
	return p, err
}

// LookupProfiles loads profiles for userIDs keyed by user ID.
func LookupProfiles(ctx context.Context, q postgres.DBTX, userIDs []string) (map[string]UserProfile, error) {
	result := make(map[string]UserProfile, len(userIDs))
	if len(userIDs) == 0 {
		return result, nil
	}
	rows, err := q.QueryContext(ctx, `
		SELECT id, email, first_name, last_name, display_name, email_verified, suspended, issuer
		  FROM syntrofic_tex.users
		 WHERE id = ANY($1::text[])`, userIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p UserProfile
		if err := rows.Scan(&p.ID, &p.Email, &p.FirstName, &p.LastName, &p.DisplayName, &p.EmailVerified, &p.Suspended, &p.Issuer); err != nil {
			return nil, err
		}
		result[p.ID] = p
	}
	return result, rows.Err()
}

// LookupProfile loads a single user profile if present.
func LookupProfile(ctx context.Context, q postgres.DBTX, userID string) (UserProfile, bool, error) {
	var p UserProfile
	err := q.QueryRowContext(ctx, `
		SELECT id, email, first_name, last_name, display_name, email_verified, suspended, issuer
		  FROM syntrofic_tex.users WHERE id = $1`, userID).
		Scan(&p.ID, &p.Email, &p.FirstName, &p.LastName, &p.DisplayName, &p.EmailVerified, &p.Suspended, &p.Issuer)
	if errors.Is(err, sql.ErrNoRows) {
		return UserProfile{}, false, nil
	}
	return p, err == nil, err
}

// LookupActiveProfile loads a single unsuspended user's profile or returns sql.ErrNoRows.
func LookupActiveProfile(ctx context.Context, q postgres.DBTX, userID string) (UserProfile, error) {
	var p UserProfile
	err := q.QueryRowContext(ctx, `
		SELECT id, email, first_name, last_name, display_name, email_verified, suspended, issuer
		  FROM syntrofic_tex.users WHERE id = $1 AND NOT suspended`, userID).
		Scan(&p.ID, &p.Email, &p.FirstName, &p.LastName, &p.DisplayName, &p.EmailVerified, &p.Suspended, &p.Issuer)
	return p, err
}

// SearchUserIDs finds user IDs whose email, display name, or full name matches search.
func SearchUserIDs(ctx context.Context, q postgres.DBTX, search string) ([]string, error) {
	if search == "" {
		return nil, nil
	}
	rows, err := q.QueryContext(ctx, `
		SELECT id FROM syntrofic_tex.users
		 WHERE strpos(lower(email), lower($1)) > 0
		    OR strpos(lower(display_name), lower($1)) > 0
		    OR strpos(lower(concat_ws(' ', first_name, last_name)), lower($1)) > 0`, search)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// FindVerifiedUserByEmail resolves the active verified non-guest user matching email.
func FindVerifiedUserByEmail(ctx context.Context, q postgres.DBTX, email string) (string, error) {
	var id string
	err := q.QueryRowContext(ctx, `
		SELECT id FROM syntrofic_tex.users
		 WHERE lower(email) = lower($1) AND email_verified AND NOT suspended AND issuer <> $2
		 ORDER BY last_logged_in DESC NULLS LAST, id LIMIT 1`, email, GuestIssuer).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// CreateGuestUserTx inserts a synthetic project-guest account.
func CreateGuestUserTx(ctx context.Context, tx *sql.Tx, userID string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.users (id,issuer,subject) VALUES ($1,$2,$1)`, userID, GuestIssuer)
	return err
}

// ListStaleGuestUserIDsTx locks up to limit aged synthetic guest user IDs for orphan pruning.
func ListStaleGuestUserIDsTx(ctx context.Context, tx *sql.Tx, limit int) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id FROM syntrofic_tex.users
		 WHERE issuer = $1 AND created_at < CURRENT_TIMESTAMP - INTERVAL '2 days'
		 ORDER BY created_at LIMIT $2 FOR UPDATE SKIP LOCKED`, GuestIssuer, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// DeleteUsersByIDTx deletes the listed user rows inside tx.
func DeleteUsersByIDTx(ctx context.Context, tx *sql.Tx, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.users WHERE id = ANY($1::text[])`, ids)
	return err
}

// CredentialRevoker clears integration credentials in the same transaction as
// user suspension or feature disabling.
type CredentialRevoker func(ctx context.Context, tx *sql.Tx, userID string, patch FeatureOverrides, fullSuspend bool) error

// RegisterCredentialRevoker registers a transactional hook run on SuspendUserTx.
func (s *Service) RegisterCredentialRevoker(fn CredentialRevoker) {
	if s != nil && fn != nil {
		s.revokers = append(s.revokers, fn)
	}
}

// SetUserSuspendedTx updates users.suspended, clears sessions and PATs, and
// invokes revokers inside tx when the suspension state changes.
func SetUserSuspendedTx(ctx context.Context, tx *sql.Tx, userID string, suspended bool, revokers ...CredentialRevoker) (bool, error) {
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
		for _, revoke := range revokers {
			if revoke == nil {
				continue
			}
			if err := revoke(ctx, tx, userID, FeatureOverrides{}, true); err != nil {
				return false, err
			}
		}
	}
	return true, nil
}

// RevokeDisabledCredentialsTx revokes PATs and external integration credentials
// whose feature flags are disabled in patch.
func RevokeDisabledCredentialsTx(ctx context.Context, tx *sql.Tx, userID string, patch FeatureOverrides, revokers ...CredentialRevoker) error {
	if patch.GitBridge != nil && !*patch.GitBridge {
		if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.git_access_tokens WHERE user_id=$1`, userID); err != nil {
			return err
		}
	}
	for _, revoke := range revokers {
		if revoke == nil {
			continue
		}
		if err := revoke(ctx, tx, userID, patch, false); err != nil {
			return err
		}
	}
	return nil
}

// SuspendUserTx updates users.suspended, clears local sessions, and triggers
// registered external credential revokers inside tx when the flag changes.
func (s *Service) SuspendUserTx(ctx context.Context, tx *sql.Tx, userID string, suspended bool) (bool, error) {
	var revokers []CredentialRevoker
	if s != nil {
		revokers = s.revokers
	}
	return SetUserSuspendedTx(ctx, tx, userID, suspended, revokers...)
}

// ErrUserNotFound indicates an absent user row.
var ErrUserNotFound = errors.New("user not found")
