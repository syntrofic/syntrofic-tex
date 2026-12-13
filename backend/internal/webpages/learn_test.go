package webpages

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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
	cfg := LearnConfig{BaseURL: "https://wiki.example", CacheDir: cache, Fetch: fetch}
	wiki, err := NewLearnWiki(cfg)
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
	if _, err := wiki.Load(t.Context(), "/learn/latex/Unknown"); !errors.Is(err, ErrLearnNotFound) {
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
	restarted, err := NewLearnWiki(cfg)
	if err != nil {
		t.Fatal(err)
	}
	stale, err := restarted.Load(t.Context(), "/learn/how-to/Working_with_figures")
	if err != nil || stale != article {
		t.Fatalf("documentation disappeared during an upstream outage: %+v, %v", stale, err)
	}

	for _, file := range files {
		old := time.Now().Add(-time.Hour)
		if err := os.Chtimes(file, old, old); err != nil {
			t.Fatal(err)
		}
	}
	cfg.Fetch = func(_ context.Context, endpoint string, _ int64) ([]byte, error) {
		uri, _ := url.Parse(endpoint)
		if uri.Query().Get("page") == "Kb/Working with figures" {
			return []byte(`{"error":{"code":"missingtitle"}}`), nil
		}
		return json.Marshal(map[string]any{"parse": map[string]any{"title": "Contents", "text": map[string]string{"*": "<p>Contents</p>"}}})
	}
	deleted, err := NewLearnWiki(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := deleted.Load(t.Context(), "/learn/how-to/Working_with_figures"); !errors.Is(err, ErrLearnNotFound) {
		t.Fatalf("deleted upstream article still served from stale cache: %v", err)
	}
}

func TestLoopbackPinnedOriginFetchAndRichMediaRewrite(t *testing.T) {
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"parse":{"title":"Stolen","text":{"*":"<p>secret</p>"}}}`))
	}))
	defer evil.Close()

	var selfURL string
	wikiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "Redirected":
			http.Redirect(w, r, selfURL+"/learn-scripts/api.php?action=parse&format=json&page=Target", http.StatusFound)
		case "CrossOrigin":
			http.Redirect(w, r, evil.URL+"/learn-scripts/api.php?action=parse&format=json&page=Stolen", http.StatusFound)
		case "Target", "Main Page":
			markup := `<img srcset="/learn-scripts/images/a.png 1x, /learn-scripts/images/b.png 2x">` +
				`<video src="/learn-scripts/media/demo.mp4" poster="/learn-scripts/images/poster.jpg"><source src="/learn-scripts/media/demo.webm" type="video/webm"></video>`
			_ = json.NewEncoder(w).Encode(map[string]any{"parse": map[string]any{"title": "Target", "text": map[string]string{"*": markup}}})
		case "Contents":
			_ = json.NewEncoder(w).Encode(map[string]any{"parse": map[string]any{"title": "Contents", "text": map[string]string{"*": "<p>Nav</p>"}}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": "missingtitle"}})
		}
	}))
	defer wikiServer.Close()
	selfURL = wikiServer.URL

	wiki, err := NewLearnWiki(LearnConfig{BaseURL: wikiServer.URL, CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	article, err := wiki.Load(t.Context(), "/learn/latex/Redirected")
	if err != nil {
		t.Fatalf("loopback pinned wiki load failed: %v", err)
	}
	for _, want := range []string{
		wikiServer.URL + "/learn-scripts/images/a.png 1x",
		wikiServer.URL + "/learn-scripts/images/b.png 2x",
		wikiServer.URL + "/learn-scripts/media/demo.mp4",
		wikiServer.URL + "/learn-scripts/images/poster.jpg",
		wikiServer.URL + "/learn-scripts/media/demo.webm",
	} {
		if !strings.Contains(string(article.Body), want) {
			t.Fatalf("missing rewritten media URL %q in %s", want, article.Body)
		}
	}
	if _, err := wiki.Load(t.Context(), "/learn/latex/CrossOrigin"); !errors.Is(err, ErrLearnUnavailable) {
		t.Fatalf("cross-origin redirect from pinned wiki returned %v, want ErrLearnUnavailable", err)
	}
}
