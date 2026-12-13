package remotesync

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/gitbridge"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

type unusedProjects struct{ ProjectBackend }

func TestOAuthStateIsSingleUseAndBoundToProviderAndSession(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_REMOTE_SYNC_TEST_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("set a disposable PostgreSQL test URL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pg, err := postgres.Open(dsn)
	check(t, err)
	defer pg.Close()
	check(t, postgres.Migrate(ctx, pg, slog.New(slog.NewTextHandler(io.Discard, nil))))
	user := fmt.Sprintf("%024x", time.Now().UnixNano())
	_, err = pg.ExecContext(ctx, `INSERT INTO syntrofic_tex.users(id,issuer,subject) VALUES ($1,'https://auth.example.test',$1)`, user)
	check(t, err)
	defer pg.Exec(`DELETE FROM syntrofic_tex.users WHERE id=$1`, user)

	var tokenRequests int
	var mu sync.Mutex
	expectedChallenge := ""
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/login/oauth/access_token" || r.URL.Path == "/oauth/token":
			tokenRequests++
			if r.Method != http.MethodPost || r.ParseForm() != nil || r.FormValue("code") != "local-authorization-code" {
				w.WriteHeader(400)
				return
			}
			sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
			if base64.RawURLEncoding.EncodeToString(sum[:]) != expectedChallenge {
				w.WriteHeader(400)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "local-provider-token", "token_type": "bearer"})
		case strings.HasSuffix(r.URL.Path, "/user"):
			if r.Header.Get("Authorization") != "Bearer local-provider-token" {
				w.WriteHeader(401)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"login": "fixture-user", "username": "fixture-user"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer fixture.Close()
	var configs []ProviderConfig
	for _, id := range []string{GitHub, GitLab, Gitea} {
		configs = append(configs, ProviderConfig{Name: id, WebURL: fixture.URL, ClientID: "local-client", ClientSecret: "local-secret"})
	}
	service, err := New(pg, unusedProjects{}, Config{PublicURL: fixture.URL, CacheDir: t.TempDir(), TokenKey: make([]byte, 32), Providers: configs})
	check(t, err)
	for _, cfg := range configs {
		p := service.providers[cfg.Name]
		location, err := service.startOAuth(ctx, p, user, "session-csrf-hash")
		check(t, err)
		u, err := url.Parse(location)
		check(t, err)
		mu.Lock()
		expectedChallenge = u.Query().Get("code_challenge")
		mu.Unlock()
		state := u.Query().Get("state")
		wantCallback := fixture.URL + "/user/" + cfg.Name + "-sync/oauth2/callback"
		if u.Query().Get("redirect_uri") != wantCallback || expectedChallenge == "" || u.Query().Get("code_challenge_method") != "S256" || state == "" {
			t.Fatalf("invalid OAuth redirect contract for %s", cfg.Name)
		}
		if err := service.completeOAuth(ctx, p, user, "different-session", state, "local-authorization-code"); !errors.Is(err, gitbridge.ErrForbidden) {
			t.Fatalf("cross-session callback accepted: %v", err)
		}
		check(t, service.completeOAuth(ctx, p, user, "session-csrf-hash", state, "local-authorization-code"))
		if err := service.completeOAuth(ctx, p, user, "session-csrf-hash", state, "local-authorization-code"); !errors.Is(err, gitbridge.ErrForbidden) {
			t.Fatalf("callback replay accepted: %v", err)
		}
		creds, err := service.credentials(ctx, p, user)
		check(t, err)
		if creds.Login != "fixture-user" || creds.Token.AccessToken != "local-provider-token" {
			t.Fatalf("lost linked identity for %s", p.name)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if tokenRequests != 3 {
		t.Fatalf("exchanged %d authorization codes", tokenRequests)
	}
}
