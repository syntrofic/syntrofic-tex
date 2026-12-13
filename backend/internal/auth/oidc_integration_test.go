package auth

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"golang.org/x/oauth2"
)

func TestOIDCWithPostgres(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := postgres.Migrate(t.Context(), db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	issuer := newMockIssuer(t)
	mux := http.NewServeMux()
	app := httptest.NewServer(mux)
	t.Cleanup(app.Close)
	cfg := Config{Issuer: issuer.URL, ClientID: "local-app", ClientSecret: "fixture-secret", RedirectURL: app.URL + DefaultCallbackPath}
	service, err := New(t.Context(), db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	router := http.NewServeMux()
	service.Register(router)
	router.HandleFunc("GET /whoami", func(w http.ResponseWriter, r *http.Request) {
		user, ok := CurrentUser(r.Context())
		if !ok {
			http.Error(w, "login required", http.StatusUnauthorized)
			return
		}
		w.Header().Set("X-Session-CSRF", CSRFToken(r.Context()))
		_ = json.NewEncoder(w).Encode(user)
	})
	mux.Handle("/", service.Middleware(router))

	browserA, browserB := newMockBrowser(t), newMockBrowser(t)
	loginA := startMockLogin(t, browserA, cfg, "/project/alpha?theme=dark")
	callbackA := issuer.callback(loginA, "first-subject", loginA.Get("nonce"))
	loginB := startMockLogin(t, browserB, cfg, "//untrusted.example")
	request(t, browserB, http.MethodGet, callbackA, nil, nil, http.StatusBadRequest)
	request(t, browserA, http.MethodGet, callbackA+"&state="+url.QueryEscape(loginA.Get("state")), nil, nil, http.StatusBadRequest)
	hdr, _ := request(t, browserA, http.MethodGet, callbackA, nil, nil, http.StatusSeeOther)
	if hdr.Get("Location") != "/project/alpha?theme=dark" {
		t.Fatal("lost local return path")
	}
	request(t, browserA, http.MethodGet, callbackA, nil, nil, http.StatusBadRequest)
	userA, csrf := currentMockUser(t, browserA, app.URL)

	wrongNonce := issuer.callback(loginB, "second-subject", "wrong-nonce")
	request(t, browserB, http.MethodGet, wrongNonce, nil, nil, http.StatusUnauthorized)
	request(t, browserB, http.MethodGet, app.URL+"/whoami", nil, nil, http.StatusUnauthorized)
	loginB = startMockLogin(t, browserB, cfg, "//untrusted.example")
	hdr, _ = request(t, browserB, http.MethodGet, issuer.callback(loginB, "second-subject", loginB.Get("nonce")), nil, nil, http.StatusSeeOther)
	if hdr.Get("Location") != "/project" {
		t.Fatal("accepted external return path")
	}
	userB, _ := currentMockUser(t, browserB, app.URL)
	if userA.Email != userB.Email || userA.ID == userB.ID || len(userA.ID) != 24 {
		t.Fatal("OIDC identities sharing an email were not kept separate")
	}

	base, _ := url.Parse(app.URL)
	cookies := browserA.Jar.Cookies(base)
	if len(cookies) != 1 || cookies[0].Name != sessionCookie {
		t.Fatal("expected only the established session cookie")
	}
	if csrf != csrfToken(cookies[0].Value) || csrf == cookies[0].Value {
		t.Fatal("invalid session CSRF derivation")
	}
	restarted, err := New(t.Context(), db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	restartRequest := httptest.NewRequest(http.MethodGet, "/whoami", nil)
	restartRequest.AddCookie(cookies[0])
	response := httptest.NewRecorder()
	restarted.Middleware(router).ServeHTTP(response, restartRequest)
	if response.Code != http.StatusOK || response.Header().Get("X-Session-CSRF") != csrf {
		t.Fatal("session did not survive recreating the auth service")
	}

	request(t, browserA, http.MethodPost, app.URL+"/logout", nil, nil, http.StatusForbidden)
	form := url.Values{"_csrf": {csrf}}
	request(t, browserA, http.MethodPost, app.URL+"/logout", strings.NewReader(form.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, http.StatusSeeOther)
	staleLogoutBrowser := newMockBrowser(t)
	staleLogoutBrowser.Jar.SetCookies(base, cookies)
	request(t, staleLogoutBrowser, http.MethodPost, app.URL+"/logout", nil, nil, http.StatusSeeOther)

	newBrowser := newMockBrowser(t)
	newBrowser.Jar.SetCookies(base, cookies)
	request(t, newBrowser, http.MethodGet, app.URL+"/whoami", nil, nil, http.StatusUnauthorized)
	if len(newBrowser.Jar.Cookies(base)) != 0 {
		t.Fatal("expected Middleware to clear stale revoked session cookie")
	}
	loginA = startMockLogin(t, browserA, cfg, "/project")
	request(t, browserA, http.MethodGet, issuer.callback(loginA, "first-subject", loginA.Get("nonce")), nil, nil, http.StatusSeeOther)
	userAfter, csrfAfter := currentMockUser(t, browserA, app.URL)
	if userAfter.ID != userA.ID || csrfAfter == csrf {
		t.Fatal("relogin did not preserve identity and rotate session")
	}
}

type mockCode struct {
	Challenge, Nonce, Subject, Redirect string
}

type mockIssuer struct {
	*httptest.Server
	key   *rsa.PrivateKey
	codes sync.Map
}

func newMockIssuer(t *testing.T) *mockIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	server := &mockIssuer{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": server.URL, "authorization_endpoint": server.URL + "/authorize", "token_endpoint": server.URL + "/token",
			"jwks_uri": server.URL + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, _ *http.Request) {
		encode := base64.RawURLEncoding.EncodeToString
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kid": "test", "kty": "RSA", "alg": "RS256", "use": "sig",
			"n": encode(key.N.Bytes()), "e": encode(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("POST /token", server.token)
	server.Server = httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func (s *mockIssuer) callback(auth url.Values, subject, nonce string) string {
	code := newToken()
	s.codes.Store(code, mockCode{
		Challenge: auth.Get("code_challenge"), Nonce: nonce, Subject: subject, Redirect: auth.Get("redirect_uri"),
	})
	return auth.Get("redirect_uri") + "?" + (url.Values{"code": {code}, "state": {auth.Get("state")}}).Encode()
}

func (s *mockIssuer) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad token request", http.StatusBadRequest)
		return
	}
	client, secret, ok := r.BasicAuth()
	if !ok {
		client, secret = r.Form.Get("client_id"), r.Form.Get("client_secret")
	}
	value, found := s.codes.LoadAndDelete(r.Form.Get("code"))
	if !found || client != "local-app" || secret != "fixture-secret" {
		http.Error(w, "bad token request", http.StatusBadRequest)
		return
	}
	code := value.(mockCode)
	if code.Challenge != oauth2.S256ChallengeFromVerifier(r.Form.Get("code_verifier")) || code.Redirect != r.Form.Get("redirect_uri") {
		http.Error(w, "bad code verifier or redirect URI", http.StatusBadRequest)
		return
	}
	now := time.Now()
	payload, _ := json.Marshal(map[string]any{
		"iss": s.URL, "sub": code.Subject, "aud": "local-app", "nonce": code.Nonce,
		"iat": now.Unix(), "exp": now.Add(time.Minute).Unix(), "email": "same@example.test", "email_verified": true,
		"given_name": "Local", "family_name": "Test",
	})
	encode := base64.RawURLEncoding.EncodeToString
	data := encode([]byte(`{"alg":"RS256","kid":"test"}`)) + "." + encode(payload)
	hash := sha256.Sum256([]byte(data))
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, hash[:])
	if err != nil {
		http.Error(w, "cannot sign token", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "local-access-token", "token_type": "Bearer", "id_token": data + "." + encode(sig)})
}

func newMockBrowser(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Jar: jar, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

func startMockLogin(t *testing.T, client *http.Client, cfg Config, returnTo string) url.Values {
	t.Helper()
	h, _ := request(t, client, http.MethodGet, strings.TrimSuffix(cfg.RedirectURL, DefaultCallbackPath)+"/login?redir="+url.QueryEscape(returnTo), nil, nil, http.StatusFound)
	location, err := url.Parse(h.Get("Location"))
	if err != nil || location.Scheme+"://"+location.Host+location.Path != cfg.Issuer+"/authorize" {
		t.Fatal("did not redirect directly to the configured OIDC provider")
	}
	query := location.Query()
	if query.Get("code_challenge_method") != "S256" || query.Get("code_challenge") == "" ||
		query.Get("state") == "" || query.Get("nonce") == "" || query.Get("state") == query.Get("nonce") {
		t.Fatal("authorization request did not bind PKCE, state and nonce")
	}
	return query
}

func currentMockUser(t *testing.T, client *http.Client, base string) (User, string) {
	t.Helper()
	h, body := request(t, client, http.MethodGet, base+"/whoami", nil, nil, http.StatusOK)
	var user User
	if err := json.Unmarshal(body, &user); err != nil {
		t.Fatal(err)
	}
	return user, h.Get("X-Session-CSRF")
}

func request(t *testing.T, client *http.Client, method, endpoint string, body io.Reader, headers map[string]string, status int) (http.Header, []byte) {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), method, endpoint, body)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range headers {
		r.Header.Set(name, value)
	}
	resp, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != status {
		t.Fatalf("%s %s: status %d, want %d", method, r.URL.Path, resp.StatusCode, status)
	}
	return resp.Header, data
}
