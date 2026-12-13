// Package learn serves cached MediaWiki articles for the original Learn pages.
package webpages

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"net/http"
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
	ErrLearnNotFound    = errors.New("documentation page not found")
	ErrLearnUnavailable = errors.New("documentation is temporarily unavailable")
	wikiHost            = regexp.MustCompile(`^[a-zA-Z0-9.:\[\]-]+$`)
)

type LearnConfig struct {
	BaseURL  string
	CacheDir string
	CacheAge time.Duration
	Fetch    func(context.Context, string, int64) ([]byte, error)
}

type LearnWiki struct {
	base     *url.URL
	cache    string
	age      time.Duration
	fetch    func(context.Context, string, int64) ([]byte, error)
	policy   *bluemonday.Policy
	requests singleflight.Group
}

type LearnArticle struct {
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

func NewLearnWiki(config LearnConfig) (*LearnWiki, error) {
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
		if remotefiles.ValidPublicTarget(base.String()) {
			config.Fetch = remotefiles.Fetch
		} else {
			config.Fetch = pinnedOriginFetch(base)
		}
	}
	return &LearnWiki{base: base, cache: config.CacheDir, age: config.CacheAge, fetch: config.Fetch, policy: htmlPolicy()}, nil
}

func pinnedOriginFetch(base *url.URL) func(context.Context, string, int64) ([]byte, error) {
	client := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			Proxy:                  nil,
			TLSHandshakeTimeout:    10 * time.Second,
			ResponseHeaderTimeout:  15 * time.Second,
			IdleConnTimeout:        45 * time.Second,
			MaxIdleConns:           10,
			MaxIdleConnsPerHost:    2,
			MaxResponseHeaderBytes: 32 << 10,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 || req.URL.User != nil || req.URL.Scheme != base.Scheme || !strings.EqualFold(req.URL.Host, base.Host) {
				return remotefiles.ErrAddress
			}
			req.Header.Del("Referer")
			return nil
		},
	}
	return func(ctx context.Context, rawURL string, maxBytes int64) ([]byte, error) {
		target, err := url.Parse(rawURL)
		if err != nil || target.User != nil || target.Scheme != base.Scheme || !strings.EqualFold(target.Host, base.Host) {
			return nil, remotefiles.ErrAddress
		}
		if maxBytes < 0 {
			return nil, remotefiles.ErrTooLarge
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
		if err != nil {
			return nil, remotefiles.ErrAddress
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, remotefiles.ErrUnavailable
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, remotefiles.ErrUnavailable
		}
		if resp.ContentLength > maxBytes {
			return nil, remotefiles.ErrTooLarge
		}
		limited := &io.LimitedReader{R: resp.Body, N: maxBytes}
		data, err := io.ReadAll(limited)
		if err != nil {
			return nil, remotefiles.ErrUnavailable
		}
		if limited.N == 0 {
			var extra [1]byte
			if n, err := io.ReadFull(resp.Body, extra[:]); n != 0 {
				return nil, remotefiles.ErrTooLarge
			} else if !errors.Is(err, io.EOF) {
				return nil, remotefiles.ErrUnavailable
			}
		}
		return data, nil
	}
}

func (s *LearnWiki) MediaOrigin() string { return s.base.Scheme + "://" + s.base.Host }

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
		return "", ErrLearnNotFound
	}
	return prefix + name, nil
}

func (s *LearnWiki) Load(ctx context.Context, pathname string) (LearnArticle, error) {
	title, err := TitleForPath(pathname)
	if err != nil {
		return LearnArticle{}, err
	}
	page, err := s.page(ctx, title)
	if err != nil {
		return LearnArticle{}, err
	}
	contents, err := s.page(ctx, "Contents")
	if err != nil {
		return LearnArticle{}, err
	}
	name := page.Title[strings.LastIndexByte(page.Title, '/')+1:]
	return LearnArticle{Title: name, Body: s.sanitize(page.Text.HTML), Sidebar: s.sanitize(contents.Text.HTML)}, nil
}

func (s *LearnWiki) page(ctx context.Context, title string) (wikiPage, error) {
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

func (s *LearnWiki) cachedPage(ctx context.Context, title string) (wikiPage, error) {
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
	if errors.Is(err, ErrLearnNotFound) {
		_ = os.Remove(filename)
		return wikiPage{}, ErrLearnNotFound
	}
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

func (s *LearnWiki) fetchPage(ctx context.Context, title string) (wikiPage, error) {
	endpoint := s.base.JoinPath("learn-scripts", "api.php")
	endpoint.RawQuery = (url.Values{
		"action": {"parse"}, "page": {title}, "format": {"json"}, "redirects": {"true"},
	}).Encode()
	body, err := s.fetch(ctx, endpoint.String(), maxArticleBytes)
	if err != nil || len(body) > maxArticleBytes {
		return wikiPage{}, ErrLearnUnavailable
	}
	var result struct {
		Page  *wikiPage `json:"parse"`
		Error *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &result) != nil {
		return wikiPage{}, ErrLearnUnavailable
	}
	if result.Error != nil && (result.Error.Code == "missingtitle" || result.Error.Code == "invalidtitle") {
		return wikiPage{}, ErrLearnNotFound
	}
	if result.Page == nil || result.Page.Title == "" {
		return wikiPage{}, ErrLearnUnavailable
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
