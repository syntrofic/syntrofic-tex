package learn

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestArticleCacheAndSafeMarkup(t *testing.T) {
	cache := t.TempDir()
	var requested []string
	fetch := func(_ context.Context, endpoint string, limit int64) ([]byte, error) {
		uri, err := url.Parse(endpoint)
		if err != nil || uri.Path != "/learn-scripts/api.php" || uri.Query().Get("action") != "parse" || limit != maxArticleBytes {
			return nil, errors.New("unexpected wiki request")
		}
		title := uri.Query().Get("page")
		requested = append(requested, title)
		if title == "Unknown" {
			return []byte(`{"error":{"code":"missingtitle"}}`), nil
		}
		markup := `<p class="guide">中文</p><a href="/learn/Main_Page">Main</a>` +
			`<img src="/learn-scripts/images/test.png" onerror="alert(1)">` +
			`<script>alert(1)</script><a href="javascript:alert(2)">bad</a>` +
			`<iframe src="/login"></iframe>`
		if title == "Contents" {
			markup = `<p>Contents fixture</p>`
		}
		return json.Marshal(map[string]any{"parse": map[string]any{"title": title, "text": map[string]string{"*": markup}}})
	}
	cfg := Config{BaseURL: "https://wiki.example", CacheDir: cache, Fetch: fetch}
	wiki, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	article, err := wiki.Load(t.Context(), "/learn/how-to/Working_with_figures")
	if err != nil || article.Title != "Working with figures" || !strings.Contains(string(article.Sidebar), "Contents fixture") {
		t.Fatalf("unexpected article %+v: %v", article, err)
	}
	for _, included := range []string{`class="guide"`, "中文", `/learn/latex/Main_Page`, `https://wiki.example/learn-scripts/images/test.png`} {
		if !strings.Contains(string(article.Body), included) {
			t.Errorf("missing markup %q in %s", included, article.Body)
		}
	}
	for _, excluded := range []string{"onerror", "alert(", `src="/login"`} {
		if strings.Contains(string(article.Body), excluded) {
			t.Errorf("unsafe markup %q in %s", excluded, article.Body)
		}
	}
	if len(requested) != 2 || requested[0] != "Kb/Working with figures" || requested[1] != "Contents" {
		t.Fatalf("incorrect wiki page mapping: %v", requested)
	}
	if _, err := wiki.Load(t.Context(), "/learn/latex/Unknown"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing article result: %v", err)
	}
	files, err := filepath.Glob(filepath.Join(cache, "*.json"))
	if err != nil || len(files) != 2 {
		t.Fatalf("cache files %v: %v", files, err)
	}
	for _, file := range files {
		old := time.Now().Add(-time.Hour)
		if err := os.Chtimes(file, old, old); err != nil {
			t.Fatal(err)
		}
	}
	cfg.Fetch = func(context.Context, string, int64) ([]byte, error) { return nil, errors.New("offline") }
	restarted, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	stale, err := restarted.Load(t.Context(), "/learn/how-to/Working_with_figures")
	if err != nil || stale != article {
		t.Fatalf("documentation disappeared during an upstream outage: %+v, %v", stale, err)
	}
}
