// Package integrations holds shared OAuth, token sealing, locking, and 3-way
// tree-merge primitives used by external provider integrations.
package integrations

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/secretbox"
)

// NoRedirectClient clones base (or allocates a new http.Client), applies
// defaultTimeout when Timeout is zero, and disables automatic redirects so OAuth
// and webhook fetches never silently forward credentials or cross origins.
func NoRedirectClient(base *http.Client, defaultTimeout time.Duration) *http.Client {
	client := &http.Client{Timeout: defaultTimeout}
	if base != nil {
		copied := *base
		if copied.Timeout == 0 {
			copied.Timeout = defaultTimeout
		}
		client = &copied
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return client
}

// Nonce generates a URL-safe base64 random token of numBytes entropy bytes.
func Nonce(numBytes int) (string, error) {
	if numBytes <= 0 {
		numBytes = 32
	}
	raw := make([]byte, numBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// SHA256Bytes returns the SHA-256 digest of value as a fresh 32-byte slice.
func SHA256Bytes(value string) []byte {
	sum := sha256.Sum256([]byte(value))
	return sum[:]
}

// SealJSON marshals value as JSON and encrypts it with box authenticated against aad.
func SealJSON[T any](box *secretbox.Box, aad string, value T) ([]byte, error) {
	if box == nil {
		return nil, errors.New("token cipher is not configured")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return box.Seal(raw, []byte(aad)), nil
}

// OpenJSON decrypts ciphertext with box authenticated against aad and unmarshals JSON into T.
func OpenJSON[T any](box *secretbox.Box, aad string, ciphertext []byte) (T, error) {
	var zero T
	if len(ciphertext) == 0 || box == nil {
		return zero, errors.New("encrypted credential missing or cipher unavailable")
	}
	plaintext, err := box.Open(ciphertext, []byte(aad))
	if err != nil {
		return zero, err
	}
	var out T
	if err := json.Unmarshal(plaintext, &out); err != nil {
		return zero, err
	}
	return out, nil
}

// AcquireAdvisoryLock obtains a PostgreSQL session advisory lock on a dedicated
// connection keyed by (key, seed) and returns its release function.
func AcquireAdvisoryLock(ctx context.Context, db *sql.DB, key string, seed int64) (func(), error) {
	lease, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := lease.ExecContext(ctx, `SELECT pg_advisory_lock(hashtextextended($1,$2))`, key, seed); err != nil {
		_ = lease.Raw(func(any) error { return driver.ErrBadConn })
		_ = lease.Close()
		return nil, err
	}
	return func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := lease.ExecContext(cleanup, `SELECT pg_advisory_unlock(hashtextextended($1,$2))`, key, seed); err != nil {
			_ = lease.Raw(func(any) error { return driver.ErrBadConn })
		}
		_ = lease.Close()
	}, nil
}
