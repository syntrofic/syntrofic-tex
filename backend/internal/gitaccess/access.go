// Package gitaccess stores the personal access tokens used by Git Bridge.
package gitaccess

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"math/big"
	"regexp"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
	"github.com/syntrofic/syntrofic-tex/backend/internal/texprofiles"
)

const (
	scope    = "git_bridge"
	tokenCap = 10
	alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
)

var (
	ErrUnauthorized = errors.New("invalid Git access token")
	errDisabled     = errors.New("Git Bridge is disabled")
	errTokenLimit   = errors.New("Personal access token count limit reached")
	errNotFound     = errors.New("Token not found")
	tokenFormat     = regexp.MustCompile(`^olp_[a-zA-Z0-9]{36}$`)
	tokenID         = regexp.MustCompile(`^[0-9a-f]{24}$`)
)

type Service struct {
	db      *sql.DB
	enabled bool
}

func New(db *sql.DB, enabled bool) *Service {
	return &Service{db: db, enabled: enabled}
}

type Token struct {
	ID         string     `json:"_id"`
	Partial    string     `json:"accessTokenPartial"`
	CreatedAt  time.Time  `json:"createdAt"`
	ExpiresAt  time.Time  `json:"accessTokenExpiresAt"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty"`
}

func (s *Service) list(ctx context.Context, userID string) ([]Token, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, token_partial, created_at, expires_at, last_used_at
		  FROM syntrofic_tex.git_access_tokens
		 WHERE user_id=$1 ORDER BY created_at DESC, id DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tokens := []Token{}
	for rows.Next() {
		var token Token
		if err := rows.Scan(&token.ID, &token.Partial, &token.CreatedAt, &token.ExpiresAt, &token.LastUsedAt); err != nil {
			return nil, err
		}
		tokens = append(tokens, token)
	}
	return tokens, rows.Err()
}

func generate() (string, error) {
	var secret [40]byte
	copy(secret[:], "olp_")
	size := big.NewInt(int64(len(alphabet)))
	for i := 4; i < len(secret); i++ {
		index, err := rand.Int(rand.Reader, size)
		if err != nil {
			return "", err
		}
		secret[i] = alphabet[index.Int64()]
	}
	return string(secret[:]), nil
}

func (s *Service) create(ctx context.Context, userID string) (string, error) {
	if !s.enabled {
		return "", errDisabled
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	// Serialize account token creation across servers so concurrent requests
	// cannot exceed the same per-account limit.
	var owner string
	var suspended bool
	err = tx.QueryRowContext(ctx, `SELECT id, suspended FROM syntrofic_tex.users WHERE id=$1 FOR UPDATE`, userID).Scan(&owner, &suspended)
	if errors.Is(err, sql.ErrNoRows) || suspended {
		return "", ErrUnauthorized
	}
	if err != nil {
		return "", err
	}
	features, err := accountfeatures.ForUser(ctx, tx, userID, texprofiles.DefaultTimeoutSeconds)
	if err != nil {
		return "", err
	}
	if !features.GitBridge {
		return "", errDisabled
	}
	var count int
	err = tx.QueryRowContext(ctx, `SELECT count(*) FROM syntrofic_tex.git_access_tokens WHERE user_id=$1`, userID).Scan(&count)
	if err != nil {
		return "", err
	}
	if count >= tokenCap {
		return "", errTokenLimit
	}

	var id [12]byte
	rand.Read(id[:])
	secret, err := generate()
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256([]byte(secret))
	_, err = tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.git_access_tokens (id,user_id,token_hash,token_partial)
		VALUES ($1,$2,$3,$4)`, hex.EncodeToString(id[:]), userID, digest[:], secret[:8])
	if err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return secret, nil
}

func (s *Service) revoke(ctx context.Context, userID, id string) error {
	if !tokenID.MatchString(id) {
		return errNotFound
	}
	result, err := s.db.ExecContext(ctx, `DELETE FROM syntrofic_tex.git_access_tokens WHERE id=$1 AND user_id=$2`, id, userID)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		return errNotFound
	}
	return err
}

// Authenticate validates a Git-only bearer credential and returns its account.
// The transport must separately authorize the requested project and operation.
func (s *Service) Authenticate(ctx context.Context, token string) (string, error) {
	userID, _, err := s.check(ctx, token)
	return userID, err
}

func (s *Service) check(ctx context.Context, token string) (string, time.Time, error) {
	if !s.enabled || !tokenFormat.MatchString(token) {
		return "", time.Time{}, ErrUnauthorized
	}
	digest := sha256.Sum256([]byte(token))
	var userID string
	var expires time.Time
	err := s.db.QueryRowContext(ctx, `
		UPDATE syntrofic_tex.git_access_tokens t
		   SET last_used_at=CURRENT_TIMESTAMP
		  FROM syntrofic_tex.users u
		 WHERE t.user_id=u.id
		   AND NOT u.suspended
		   AND t.token_hash=$1
		   AND t.expires_at>CURRENT_TIMESTAMP
		 RETURNING t.user_id,t.expires_at`, digest[:]).Scan(&userID, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, ErrUnauthorized
	}
	if err != nil {
		return "", time.Time{}, err
	}
	features, err := accountfeatures.ForUser(ctx, s.db, userID, texprofiles.DefaultTimeoutSeconds)
	if err != nil {
		return "", time.Time{}, err
	}
	if !features.GitBridge {
		return "", time.Time{}, ErrUnauthorized
	}
	return userID, expires, nil
}
