package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

func TestProductOriginalLearnPages(t *testing.T) {
	dsn, frontend := os.Getenv("SYNTROFIC_TEX_LEARN_TEST_DATABASE_URL"), os.Getenv("SYNTROFIC_TEX_LEARN_TEST_FRONTEND_DIR")
	if dsn == "" || frontend == "" {
		t.Skip("set a disposable PostgreSQL database and an original frontend build")
	}
	ctx := t.Context()
	configureProductTestOIDC(t)
	t.Setenv("SYNTROFIC_TEX_FRONTEND_DIR", frontend)
	t.Setenv("SYNTROFIC_TEX_ENABLE_LEARN", "true")
	t.Setenv("SYNTROFIC_TEX_LEARN_URL", "https://wiki.example.test")
	t.Setenv("SYNTROFIC_TEX_LEARN_CACHE_DIR", t.TempDir())
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := postgres.Migrate(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if err := compilejobs.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	fakeWiki := func(_ context.Context, raw string, _ int64) ([]byte, error) {
		address, err := url.Parse(raw)
		if err != nil || address.Host != "wiki.example.test" || address.Path != "/learn-scripts/api.php" {
			return nil, errors.New("unexpected fixture target")
		}
		title := address.Query().Get("page")
		pages := map[string]string{
			"Main Page":      `<p>Local documentation body.</p>`,
			"Contents":       `<a href="/learn/LaTeX_Figures">Working with figures</a>`,
			"LaTeX Figures":  `<p>Figures fixture.</p><script>unexpectedActiveContent()</script>`,
			"Kb/Useful tips": `<p>Knowledge Base fixture.</p>`,
		}
		content, ok := pages[title]
		if !ok {
			return []byte(`{"error":{"code":"missingtitle"}}`), nil
		}
		return json.Marshal(map[string]any{"parse": map[string]any{"title": title, "text": map[string]string{"*": content}}})
	}
	handler, err := newProductWithClients(ctx, db, productIntegrationClients{learnFetch: fakeWiki})
	if err != nil {
		t.Fatal(err)
	}
	defer closeProduct(handler)
	for _, test := range []struct {
		path, marker string
		status       int
	}{
		{"/learn", "Local documentation body.", http.StatusOK},
		{"/learn/latex/LaTeX_Figures", "Figures fixture.", http.StatusOK},
		{"/learn/how-to/Useful_tips", "Knowledge Base fixture.", http.StatusOK},
		{"/learn/missing", "404", http.StatusNotFound},
	} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, test.path, nil))
		if w.Code != test.status || !strings.Contains(w.Body.String(), test.marker) || strings.Contains(w.Body.String(), "unexpectedActiveContent") {
			t.Fatalf("%s returned %d without the expected safe documentation", test.path, w.Code)
		}
	}
	chrome := os.Getenv("SYNTROFIC_TEX_CHROME")
	if chrome == "" {
		return
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	repo, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(ctx, "node", filepath.Join(repo, "backend", "frontend", "test-learn.cjs"),
		filepath.Join(repo, "prototypes", "collaboration", "node_modules", "playwright-core"), chrome, server.URL)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("original documentation in Chrome: %v\n%s", err, output)
	}
}
