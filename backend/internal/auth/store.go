package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"time"
)

var ErrSuspended = errors.New("account suspended")

const (
	loginLifetime   = 10 * time.Minute
	sessionLifetime = 7 * 24 * time.Hour
)

type User struct {
	ID            string
	Email         string
	EmailVerified bool
	FirstName     string
	LastName      string
	DisplayName   string
	Username      string
}

type loginFlow struct {
	Nonce, Verifier, ReturnPath string
}

func newToken() string {
	var data [32]byte
	rand.Read(data[:])
	return base64.RawURLEncoding.EncodeToString(data[:])
}

func validToken(token string) bool {
	if len(token) != base64.RawURLEncoding.EncodedLen(32) {
		return false
	}
	_, err := base64.RawURLEncoding.Strict().DecodeString(token)
	return err == nil
}

func tokenHash(token string) []byte {
	hash := sha256.Sum256([]byte(token))
	return hash[:]
}

func (s *Service) storeFlow(ctx context.Context, state, browser string, flow loginFlow) error {
	_, err := s.db.ExecContext(ctx, `
		WITH expired_flows AS (
			DELETE FROM syntrofic_tex.login_flows WHERE state_hash IN (
				SELECT state_hash FROM syntrofic_tex.login_flows
				WHERE expires_at <= CURRENT_TIMESTAMP
				ORDER BY expires_at LIMIT 32 FOR UPDATE SKIP LOCKED
			)
		), expired_sessions AS (
			DELETE FROM syntrofic_tex.sessions WHERE token_hash IN (
				SELECT token_hash FROM syntrofic_tex.sessions
				WHERE expires_at <= CURRENT_TIMESTAMP
				ORDER BY expires_at LIMIT 32 FOR UPDATE SKIP LOCKED
			)
		)
		INSERT INTO syntrofic_tex.login_flows
			(state_hash, browser_hash, nonce, verifier, return_path, expires_at)
		VALUES ($1, $2, $3, $4, $5, CURRENT_TIMESTAMP + ($6 * interval '1 second'))`,
		tokenHash(state), tokenHash(browser), flow.Nonce, flow.Verifier, flow.ReturnPath, loginLifetime.Seconds())
	return err
}

func (s *Service) consumeFlow(ctx context.Context, state, browser string) (loginFlow, error) {
	var flow loginFlow
	err := s.db.QueryRowContext(ctx, `
		DELETE FROM syntrofic_tex.login_flows
		WHERE state_hash = $1 AND browser_hash = $2 AND expires_at > CURRENT_TIMESTAMP
		RETURNING nonce, verifier, return_path`, tokenHash(state), tokenHash(browser)).Scan(
		&flow.Nonce, &flow.Verifier, &flow.ReturnPath)
	return flow, err
}

func (s *Service) createSession(ctx context.Context, account identity, previousToken, ipAddress string) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	var newID [12]byte
	rand.Read(newID[:])
	var userID string
	var suspended bool
	err = tx.QueryRowContext(ctx, `
		INSERT INTO syntrofic_tex.users
			(id, issuer, subject, email, email_verified, first_name, last_name, display_name, username, login_count, last_logged_in, last_login_ip)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 1, CURRENT_TIMESTAMP, $10)
		ON CONFLICT (issuer, subject) DO UPDATE SET
			email = EXCLUDED.email, email_verified = EXCLUDED.email_verified,
			first_name = EXCLUDED.first_name, last_name = EXCLUDED.last_name,
			display_name = EXCLUDED.display_name, username = EXCLUDED.username,
			login_count = syntrofic_tex.users.login_count + 1, last_logged_in = CURRENT_TIMESTAMP,
			last_login_ip = EXCLUDED.last_login_ip, updated_at = CURRENT_TIMESTAMP
		RETURNING id, suspended`, hex.EncodeToString(newID[:]), account.Issuer, account.Subject, account.Email, account.EmailVerified,
		account.FirstName, account.LastName, account.DisplayName, account.Username, ipAddress).Scan(&userID, &suspended)
	if err != nil {
		return "", err
	}
	if suspended {
		return "", ErrSuspended
	}
	if previousToken != "" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.sessions WHERE token_hash = $1`, tokenHash(previousToken)); err != nil {
			return "", err
		}
	}
	token := newToken()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.sessions (token_hash, user_id, ip_address, expires_at)
		VALUES ($1, $2, $3, CURRENT_TIMESTAMP + ($4 * interval '1 second'))`,
		tokenHash(token), userID, ipAddress, sessionLifetime.Seconds()); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return token, nil
}

func (s *Service) sessionUser(ctx context.Context, token string) (User, error) {
	var user User
	err := s.db.QueryRowContext(ctx, `
		SELECT u.id, u.email, u.email_verified, u.first_name, u.last_name, u.display_name, u.username
		FROM syntrofic_tex.sessions s
		JOIN syntrofic_tex.users u ON u.id = s.user_id
		WHERE s.token_hash = $1 AND s.expires_at > CURRENT_TIMESTAMP AND NOT u.suspended`, tokenHash(token)).Scan(
		&user.ID, &user.Email, &user.EmailVerified, &user.FirstName, &user.LastName, &user.DisplayName, &user.Username)
	return user, err
}

func (s *Service) revokeSession(ctx context.Context, token string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM syntrofic_tex.sessions WHERE token_hash = $1`, tokenHash(token))
	return err
}
