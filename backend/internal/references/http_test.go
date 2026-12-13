package references

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestWriteLinkedErrorShapes(t *testing.T) {
	rec := httptest.NewRecorder()
	writeLinkedError(rec, errReconnect)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("errReconnect status = %d, want 400", rec.Code)
	}
	var relinkBody map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &relinkBody); err != nil || relinkBody["relink"] != true {
		t.Fatalf("errReconnect body = %s", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	writeLinkedError(rec, errRateLimited)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("errRateLimited status = %d, want 429", rec.Code)
	}
	var rateBody map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &rateBody); err != nil || rateBody["message"] != "rate_limited" {
		t.Fatalf("errRateLimited body = %s", rec.Body.String())
	}
}

func TestProviderRequestReturnsRateLimitedOn429(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)

	_, _, err := providerRequest(t.Context(), srv.Client(), http.MethodGet, srv.URL, http.Header{}, 1024)
	if err != errRateLimited {
		t.Fatalf("got %v, want errRateLimited", err)
	}
}

func TestNextPageGuardsOriginPathUserinfoAndSelfLoop(t *testing.T) {
	current := "https://api.zotero.org/users/123/items?start=0&limit=100"
	next, err := nextPage(current, `<https://api.zotero.org/users/123/items?start=100&limit=100>; rel="next"`)
	if err != nil || next != "https://api.zotero.org/users/123/items?start=100&limit=100" {
		t.Fatalf("valid nextPage = (%q, %v)", next, err)
	}
	if got, err := nextPage(current, `<https://api.zotero.org/users/123/items?start=0>; rel="prev"`); err != nil || got != "" {
		t.Fatalf("missing rel=next = (%q, %v)", got, err)
	}
	for _, bad := range []string{
		`<http://api.zotero.org/users/123/items?start=100>; rel="next"`,
		`<https://evil.example/users/123/items?start=100>; rel="next"`,
		`<https://api.zotero.org/other/path?start=100>; rel="next"`,
		`<https://user:pass@api.zotero.org/users/123/items?start=100>; rel="next"`,
		`<https://api.zotero.org/users/123/items?start=100#frag>; rel="next"`,
		`<` + current + `>; rel="next"`,
	} {
		if _, err := nextPage(current, bad); !errors.Is(err, errRemote) {
			t.Fatalf("header %q returned %v, want errRemote", bad, err)
		}
	}
}

func TestReferencesLinkedFilesFeatureGateAndUserRateLimit(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_REFERENCES_TEST_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_DATABASE_URL for PostgreSQL references test")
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

	oidc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := "http://" + r.Host
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer": origin, "authorization_endpoint": origin + "/authorize",
			"token_endpoint": origin + "/token", "jwks_uri": origin + "/jwks",
		})
	}))
	defer oidc.Close()
	identity, err := auth.New(ctx, db, auth.Config{
		Issuer: oidc.URL, ClientID: "test-ref", ClientSecret: "secret",
		RedirectURL: "http://127.0.0.1:8080/auth/callback",
	})
	if err != nil {
		t.Fatal(err)
	}

	var raw [32]byte
	_, _ = rand.Read(raw[:])
	owner := hex.EncodeToString(raw[:12])
	token := base64.RawURLEncoding.EncodeToString(raw[:])
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users (id, issuer, subject, email) VALUES ($1, 'ref-test', $1, 'ref@example.com')`, owner); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(token))
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.sessions (token_hash, user_id, expires_at) VALUES ($1, $2, CURRENT_TIMESTAMP + interval '1 hour')`, digest[:], owner); err != nil {
		t.Fatal(err)
	}

	projSvc := projects.New(db)
	proj, err := projSvc.Create(ctx, owner, "References Project", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE id = $1`, proj.ID)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id = $1`, owner)
	})
	view, err := projSvc.OpenProject(ctx, owner, proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	rootFolderID := view.RootFolder[0].ID

	key := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	svc, err := New(db, projSvc, Config{
		PublicURL:     "http://127.0.0.1:8080",
		EncryptionKey: key,
		Zotero:        OAuthClient{ID: "zid", Secret: "zsec"},
		Mendeley:      OAuthClient{ID: "mid", Secret: "msec"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.ConfigureLinkedFiles("url,project_file", nil, func(_ context.Context, addr string, _ int64) ([]byte, error) {
		return []byte("@article{test, title={" + addr + "}}\n"), nil
	}); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	svc.Register(mux)
	app := identity.Middleware(mux)

	reqJSON := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.AddCookie(&http.Cookie{Name: "syntrofic_tex_session", Value: token})
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		return rec
	}

	// Linked URL creation + refresh.
	created := reqJSON("POST", "/project/"+proj.ID+"/linked_file",
		`{"name":"refs.bib","parent_folder_id":"`+rootFolderID+`","provider":"url","data":{"url":"https://example.com/refs.bib"}}`)
	if created.Code != http.StatusOK {
		t.Fatalf("create linked URL returned %d: %s", created.Code, created.Body.String())
	}
	var createdOut struct {
		NewFileID string `json:"new_file_id"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &createdOut); err != nil || createdOut.NewFileID == "" {
		t.Fatalf("unexpected linked file response: %s", created.Body.String())
	}
	refreshed := reqJSON("POST", "/project/"+proj.ID+"/linked_file/"+createdOut.NewFileID+"/refresh", `{"shouldReindexReferences":true}`)
	if refreshed.Code != http.StatusOK {
		t.Fatalf("refresh linked URL returned %d: %s", refreshed.Code, refreshed.Body.String())
	}

	// Disabling zotero feature blocks /zotero/groups and /user/zotero/oauth while keeping /zotero/unlink available.
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.account_feature_overrides (user_id, zotero) VALUES ($1, false)`, owner); err != nil {
		t.Fatal(err)
	}
	if rec := reqJSON("GET", "/zotero/groups", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("disabled zotero /zotero/groups = %d, want 403", rec.Code)
	}
	if rec := reqJSON("GET", "/user/zotero/oauth", ""); rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), "oauth-error=zotero") {
		t.Fatalf("disabled zotero oauth start = (%d, %q)", rec.Code, rec.Header().Get("Location"))
	}
	if rec := reqJSON("POST", "/zotero/unlink", ""); rec.Code != http.StatusOK {
		t.Fatalf("unlink while disabled = %d, want 200", rec.Code)
	}

	// Per-user rate limit triggers errLinkRate across projects after 120 ops/min.
	for i := 0; i < 120; i++ {
		_ = svc.allowUserLinkedOperation(owner, "index")
	}
	if rec := reqJSON("POST", "/project/"+proj.ID+"/references/indexAll", `{"shouldBroadcast":false}`); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on per-user linked operation cap, got %d (%s)", rec.Code, rec.Body.String())
	}
}
