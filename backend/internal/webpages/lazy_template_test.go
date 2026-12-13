package webpages

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/syntrofic/syntrofic-tex/backend/internal/preferences"
)

type countingFS struct {
	fs.FS
	reads atomic.Int64
}

func (c *countingFS) Open(name string) (fs.File, error) {
	if strings.HasPrefix(name, "locales/") {
		c.reads.Add(1)
	}
	return c.FS.Open(name)
}

func TestLazyTemplateLoadsLocalesOnDemandAndConcurrently(t *testing.T) {
	mem := fstest.MapFS{
		"page.gohtml":                {Data: []byte(`<html lang="en">{{.ScriptNonce}}</html>`)},
		"locales/zh-CN/page.gohtml":  {Data: []byte(`<html lang="zh-CN">{{.ScriptNonce}}</html>`)},
		"locales/fr/page.gohtml":     {Data: []byte(`<html lang="fr">{{.ScriptNonce}}</html>`)},
		"locales/de/page.gohtml":     {Data: []byte(`<html lang="de">{{.ScriptNonce}}</html>`)},
		"locales/broken/page.gohtml": {Data: []byte(`{{.Invalid`)},
	}
	counted := &countingFS{FS: mem}

	tmpl, err := loadTemplate(counted, "page.gohtml", pageData{})
	if err != nil {
		t.Fatal(err)
	}
	if reads := counted.reads.Load(); reads != 0 {
		t.Fatalf("startup read %d localized templates, want 0", reads)
	}

	// Render missing locale ("ja") multiple times and verify negative caching.
	for range 3 {
		page := pageData{ScriptNonce: "n1", Preferences: preferences.State{Locale: "ja"}}
		rec := httptest.NewRecorder()
		renderPage(rec, tmpl, page, page, false)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `<html lang="en">n1</html>`) {
			t.Fatalf("unexpected fallback render: code=%d body=%q", rec.Code, rec.Body.String())
		}
	}
	if reads := counted.reads.Load(); reads != 1 {
		t.Fatalf("missing locale caused %d FS opens, want 1 (negative cached)", reads)
	}

	// Render zh-CN, fr, de concurrently across 32 goroutines under -race.
	locales := []string{"zh-CN", "fr", "de", ""}
	var wg sync.WaitGroup
	for g := range 32 {
		locale := locales[g%len(locales)]
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 5 {
				page := pageData{ScriptNonce: "nonce", Preferences: preferences.State{Locale: locale}}
				rec := httptest.NewRecorder()
				renderPage(rec, tmpl, page, page, false)
				wantLang := locale
				if wantLang == "" {
					wantLang = "en"
				}
				if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `<html lang="`+wantLang+`">`) {
					t.Errorf("locale %q render failed: code=%d body=%q", locale, rec.Code, rec.Body.String())
				}
			}
		}()
	}
	wg.Wait()

	// Exactly 4 localized FS opens total: 1 missed ("ja") + 3 hits ("zh-CN", "fr", "de").
	if reads := counted.reads.Load(); reads != 4 {
		t.Fatalf("total localized FS opens = %d, want 4", reads)
	}
}
