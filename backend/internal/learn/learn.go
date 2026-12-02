// Package learn serves cached MediaWiki articles for the original Learn pages.
package learn

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/microcosm-cc/bluemonday"
	"github.com/syntrofic/syntrofic-tex/backend/internal/remotefiles"
	"golang.org/x/sync/singleflight"
)

const maxArticleBytes = 8 << 20

var (
	ErrNotFound    = errors.New("documentation page not found")
	ErrUnavailable = errors.New("documentation is temporarily unavailable")
	wikiHost       = regexp.MustCompile(`^[a-zA-Z0-9.:\[\]-]+$`)
)

type Config struct {
	BaseURL  string
	CacheDir string
	CacheAge time.Duration
	Fetch    func(context.Context, string, int64) ([]byte, error)
}

type Service struct {
	base     *url.URL
	cache    string
	age      time.Duration
	fetch    func(context.Context, string, int64) ([]byte, error)
	policy   *bluemonday.Policy
	requests singleflight.Group
}

type Article struct {
	Title   string
	Body    template.HTML
	Sidebar template.HTML
}

type wikiPage struct {
	Title string `json:"title"`
	Text  struct {
		HTML string `json:"*"`
	} `json:"text"`
}

func New(config Config) (*Service, error) {
	if config.BaseURL == "" {
		config.BaseURL = "https://learnwiki.overleaf.com"
	}
	base, err := url.Parse(config.BaseURL)
	if err != nil || base.Hostname() == "" || !wikiHost.MatchString(base.Host) || base.User != nil || base.RawQuery != "" || base.Fragment != "" ||
		base.Opaque != "" || base.Scheme != "https" && base.Scheme != "http" {
		return nil, errors.New("documentation requires an absolute HTTP or HTTPS wiki URL")
	}
	if config.CacheDir == "" {
		return nil, errors.New("documentation requires a local cache directory")
	}
	if err := os.MkdirAll(config.CacheDir, 0700); err != nil {
		return nil, err
	}
	if config.CacheAge <= 0 {
		config.CacheAge = 5 * time.Minute
	}
	if config.Fetch == nil {
		config.Fetch = remotefiles.Fetch
	}
	return &Service{base: base, cache: config.CacheDir, age: config.CacheAge, fetch: config.Fetch, policy: htmlPolicy()}, nil
}

func (s *Service) MediaOrigin() string { return s.base.Scheme + "://" + s.base.Host }

func TitleForPath(pathname string) (string, error) {
	pathname = strings.Trim(strings.TrimPrefix(pathname, "/learn"), "/")
	section, rest, _ := strings.Cut(pathname, "/")
	var prefix string
	switch section {
	case "how-to":
		prefix = "Kb/"
		pathname = rest
	case "latex":
		pathname = rest
	}
	name := strings.TrimSpace(strings.ReplaceAll(pathname, "_", " "))
	if name == "" {
		name = "Main Page"
		if prefix != "" {
			name = "Knowledge Base"
		}
	}
	if len(name) > 1024 || !utf8.ValidString(name) || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", ErrNotFound
	}
	return prefix + name, nil
}

func (s *Service) Load(ctx context.Context, pathname string) (Article, error) {
	title, err := TitleForPath(pathname)
	if err != nil {
		return Article{}, err
	}
	page, err := s.page(ctx, title)
	if err != nil {
		return Article{}, err
	}
	contents, err := s.page(ctx, "Contents")
	if err != nil {
		return Article{}, err
	}
	name := page.Title[strings.LastIndexByte(page.Title, '/')+1:]
	return Article{Title: name, Body: s.sanitize(page.Text.HTML), Sidebar: s.sanitize(contents.Text.HTML)}, nil
}

func (s *Service) page(ctx context.Context, title string) (wikiPage, error) {
	// Concurrent visitors share the request for an expired article. Cancelling
	// one response does not cancel the refresh needed by the other visitors.
	result := s.requests.DoChan(title, func() (any, error) {
		fetch, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		return s.cachedPage(fetch, title)
	})
	select {
	case <-ctx.Done():
		return wikiPage{}, ctx.Err()
	case result := <-result:
		if result.Err != nil {
			return wikiPage{}, result.Err
		}
		return result.Val.(wikiPage), nil
	}
}

func (s *Service) cachedPage(ctx context.Context, title string) (wikiPage, error) {
	hash := sha256.Sum256([]byte(s.base.String() + "\x00" + title))
	filename := filepath.Join(s.cache, hex.EncodeToString(hash[:])+".json")
	var previous wikiPage
	if info, err := os.Stat(filename); err == nil && info.Mode().IsRegular() && info.Size() <= maxArticleBytes {
		if data, err := os.ReadFile(filename); err == nil && json.Unmarshal(data, &previous) == nil && previous.Title != "" {
			if time.Since(info.ModTime()) < s.age {
				return previous, nil
			}
		} else {
			previous = wikiPage{}
		}
	}
	page, err := s.fetchPage(ctx, title)
	if err != nil && previous.Title != "" {
		now := time.Now()
		_ = os.Chtimes(filename, now, now)
		return previous, nil
	}
	if err == nil {
		// A cache write failure does not discard a fetched page.
		_ = storePage(filename, page)
	}
	return page, err
}

func (s *Service) fetchPage(ctx context.Context, title string) (wikiPage, error) {
	endpoint := s.base.JoinPath("learn-scripts", "api.php")
	endpoint.RawQuery = (url.Values{
		"action": {"parse"}, "page": {title}, "format": {"json"}, "redirects": {"true"},
	}).Encode()
	body, err := s.fetch(ctx, endpoint.String(), maxArticleBytes)
	if err != nil || len(body) > maxArticleBytes {
		return wikiPage{}, ErrUnavailable
	}
	var result struct {
		Page  *wikiPage `json:"parse"`
		Error *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &result) != nil {
		return wikiPage{}, ErrUnavailable
	}
	if result.Error != nil && (result.Error.Code == "missingtitle" || result.Error.Code == "invalidtitle") {
		return wikiPage{}, ErrNotFound
	}
	if result.Page == nil || result.Page.Title == "" {
		return wikiPage{}, ErrUnavailable
	}
	return *result.Page, nil
}

func storePage(filename string, page wikiPage) error {
	file, err := os.CreateTemp(filepath.Dir(filename), ".wiki-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err := errors.Join(json.NewEncoder(file).Encode(page), file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), filename)
}
