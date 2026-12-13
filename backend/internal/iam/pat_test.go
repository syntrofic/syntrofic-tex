package iam

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

func TestGitAccessTokenCatalog(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_TEST_GIT_ACCESS_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_GIT_ACCESS_DATABASE_URL for the disposable PostgreSQL test")
	}
	ctx := t.Context()
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := postgres.Migrate(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	user := func() string {
		t.Helper()
		var id [12]byte
		rand.Read(id[:])
		owner := hex.EncodeToString(id[:])
		_, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users (id,issuer,subject) VALUES ($1,'http://localhost',$1)`, owner)
		if err != nil {
			t.Fatal(err)
		}
		return owner
	}
	owner, other := user(), user()
	defer func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id IN ($1,$2)`, owner, other)
	}()

	service, disabled := NewPATService(db, true), NewPATService(db, false)
	if _, err := disabled.create(ctx, owner); !errors.Is(err, errDisabled) {
		t.Fatalf("disabled token creation: %v", err)
	}
	secret, err := service.create(ctx, owner)
	if err != nil || !tokenFormat.MatchString(secret) {
		t.Fatalf("could not create compatible token: %v", err)
	}
	tokens, err := disabled.list(ctx, owner)
	if err != nil || len(tokens) != 1 || tokens[0].Partial != secret[:8] || tokens[0].LastUsedAt != nil {
		t.Fatalf("initial catalog source fields: %v", err)
	}
	token := tokens[0]
	if !token.ExpiresAt.Equal(token.CreatedAt.AddDate(1, 0, 0)) {
		t.Fatal("expected a calendar year of validity")
	}
	digest := sha256.Sum256([]byte(secret))
	var stored []byte
	err = db.QueryRowContext(ctx, `SELECT token_hash FROM syntrofic_tex.git_access_tokens WHERE id=$1`, token.ID).Scan(&stored)
	if err != nil || string(stored) != string(digest[:]) {
		t.Fatalf("stored value is not a SHA-256 digest: %v", err)
	}
	if deniedID, err := disabled.Authenticate(ctx, secret); deniedID != "" || !errors.Is(err, ErrInvalidPAT) {
		t.Fatalf("disabled authentication: %v", err)
	}
	if id, err := service.Authenticate(ctx, secret); id != owner || err != nil {
		t.Fatalf("could not authenticate owner: %v", err)
	}
	tokens, err = service.list(ctx, owner)
	if err != nil || tokens[0].LastUsedAt == nil || time.Since(*tokens[0].LastUsedAt) > time.Minute {
		t.Fatalf("last-used timestamp not updated: %v", err)
	}
	if foreign, err := service.list(ctx, other); err != nil || len(foreign) != 0 {
		t.Fatalf("foreign account can view token: %v", err)
	}
	if err := service.revoke(ctx, other, token.ID); !errors.Is(err, errNotFound) {
		t.Fatalf("foreign account can revoke token: %v", err)
	}

	mux := http.NewServeMux()
	service.Register(mux)
	call := func(method, path, bearer string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s status %d, want %d and no-store", method, path, w.Code, want)
		}
		return w
	}
	call("GET", "/oauth/personal-access-tokens", secret, http.StatusUnauthorized)
	info := call("GET", "/oauth/token/info", secret, http.StatusOK)
	if strings.Contains(info.Body.String(), secret) || !json.Valid(info.Body.Bytes()) ||
		!strings.Contains(info.Body.String(), `"scope":"git_bridge"`) {
		t.Fatal("token inspection leaked a secret or returned the wrong scope")
	}
	_, err = db.ExecContext(ctx, `UPDATE syntrofic_tex.git_access_tokens SET expires_at=CURRENT_TIMESTAMP WHERE id=$1`, token.ID)
	if err != nil {
		t.Fatal(err)
	}
	call("GET", "/oauth/token/info", secret, http.StatusUnauthorized)
	// An expired token remains visible for account cleanup and still counts
	// against the same upstream maximum of ten stored tokens.
	const attempts = 16
	results := make(chan error, attempts)
	for i := 0; i < attempts; i++ {
		go func() {
			_, err := service.create(ctx, owner)
			results <- err
		}()
	}
	var successes int
	for i := 0; i < attempts; i++ {
		switch err := <-results; {
		case err == nil:
			successes++
		case !errors.Is(err, errTokenLimit):
			t.Fatalf("unexpected concurrent create: %v", err)
		}
	}
	if successes != tokenCap-1 {
		t.Fatalf("created %d additional tokens, expected %d", successes, tokenCap-1)
	}
	active, err := service.list(ctx, owner)
	if err != nil || len(active) != tokenCap || active[len(active)-1].ID != token.ID {
		t.Fatalf("concurrent catalog order or cap: %v", err)
	}
	if err := disabled.revoke(ctx, owner, token.ID); err != nil {
		t.Fatal(err)
	}
	revocable, err := service.create(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	active, err = service.list(ctx, owner)
	if err != nil || len(active) != tokenCap {
		t.Fatalf("issued token did not replace revoked token: %v", err)
	}
	if err := service.revoke(ctx, owner, active[0].ID); err != nil {
		t.Fatal(err)
	}
	if id, err := service.Authenticate(ctx, revocable); id != "" || !errors.Is(err, ErrInvalidPAT) {
		t.Fatalf("revoked credential remains usable: %v", err)
	}
}
