// Package remotesync links editor projects with remote Git provider repositories.
package remotesync

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/gitbridge"
)

const (
	GitHub = "github"
	GitLab = "gitlab"
	Gitea  = "gitea"
)

var (
	errUnauthenticated   = errors.New("Git account needs authorization")
	errRemoteUnavailable = errors.New("Git provider is unavailable")
	errNotLinked         = errors.New("project is not linked to a Git repository")
	errRemoteNotFound    = errors.New("Git provider repository not found")
	projectID            = regexp.MustCompile(`^[0-9a-f]{24}$`)
)

type Config struct {
	PublicURL  string
	CacheDir   string
	TokenKey   []byte
	Providers  []ProviderConfig
	HTTPClient *http.Client
}

type ProviderConfig struct {
	Name, WebURL, APIURL, ClientID, ClientSecret string
	AllowInsecureHTTP                            bool
	ProxyURL                                     string
}

type ProjectBackend interface {
	Snapshot(context.Context, string, string, bool) (gitbridge.Snapshot, error)
	RemoteSyncOwner(context.Context, string, string) (bool, string, error)
	SyncTree(context.Context, string, string, int64, []gitbridge.File, string, func(*sql.Tx, int64) error) error
	ImportRemoteZIP(context.Context, string, string, io.ReaderAt, int64, func(*sql.Tx, string, int64) error) (string, error)
}

type Service struct {
	db        *sql.DB
	cache     string
	projects  ProjectBackend
	providers map[string]*provider
	cipher    cipher.AEAD
	http      *http.Client
}

func New(db *sql.DB, projects ProjectBackend, cfg Config) (*Service, error) {
	if db == nil || projects == nil || len(cfg.TokenKey) != 32 || cfg.CacheDir == "" {
		return nil, errors.New("remote Git sync requires PostgreSQL, project storage, a cache directory and a 32-byte token key")
	}
	public, err := configuredURL(cfg.PublicURL)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(cfg.TokenKey)
	if err != nil {
		return nil, err
	}
	seal, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	cache, err := filepath.Abs(cfg.CacheDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cache, 0700); err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 45 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if cfg.HTTPClient != nil {
		copied := *cfg.HTTPClient
		if copied.Timeout == 0 {
			copied.Timeout = 45 * time.Second
		}
		copied.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client = &copied
	}
	s := &Service{db: db, cache: cache, projects: projects, cipher: seal, providers: map[string]*provider{}, http: client}
	for _, config := range cfg.Providers {
		if s.providers[config.Name] != nil {
			return nil, errors.New("duplicate remote Git provider")
		}
		p, err := newProvider(public, config)
		if err != nil {
			return nil, err
		}
		s.providers[config.Name] = p
	}
	return s, nil
}

func (s *Service) Enabled(name string) bool { return s.providers[name] != nil }
func (s *Service) URL(name string) string {
	if p := s.providers[name]; p != nil {
		return strings.TrimSuffix(p.web.String(), "/")
	}
	return ""
}

func (s *Service) client(p *provider) *http.Client {
	if p != nil && p.httpClient != nil {
		return p.httpClient
	}
	return s.http
}

func configuredURL(raw string) (*url.URL, error) {
	return configuredProviderURL(raw, false)
}

func configuredProviderURL(raw string, allowInsecureHTTP bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Host == "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return nil, errors.New("invalid Git service URL")
	}
	if u.Scheme != "https" && (u.Scheme != "http" || (!allowInsecureHTTP && !loopbackHost(u.Hostname()))) {
		return nil, errors.New("Git service URLs require HTTPS or a local loopback URL")
	}
	return u, nil
}

func loopbackHost(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}
