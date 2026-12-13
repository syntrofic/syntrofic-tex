package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/syntrofic/syntrofic-tex/backend/internal/dropboxsync"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/remotesync"
)

type productIntegrationClients struct {
	openInFetch     func(context.Context, string, int64) ([]byte, error)
	linkedFileFetch func(context.Context, string, int64) ([]byte, error)
	learnFetch      func(context.Context, string, int64) ([]byte, error)
	references      *http.Client
	dropbox         *http.Client
}

func newProductWithDropboxClient(ctx context.Context, db *sql.DB, client *http.Client) (http.Handler, error) {
	return newProductWithClients(ctx, db, productIntegrationClients{dropbox: client})
}

func newRemoteGit(db *sql.DB, backend *projects.GitProjectBackend, client *http.Client) (*remotesync.Service, error) {
	providers := make([]remotesync.ProviderConfig, 0, 3)
	for _, name := range []string{remotesync.GitHub, remotesync.GitLab, remotesync.Gitea} {
		prefix := "SYNTROFIC_TEX_" + strings.ToUpper(name) + "_SYNC_"
		clientID, secret := os.Getenv(prefix+"CLIENT_ID"), os.Getenv(prefix+"CLIENT_SECRET")
		if clientID == "" && secret == "" {
			continue
		}
		providers = append(providers, remotesync.ProviderConfig{
			Name: name, ClientID: clientID, ClientSecret: secret,
			WebURL:            os.Getenv(prefix + "WEB_URL"),
			APIURL:            os.Getenv(prefix + "API_URL"),
			AllowInsecureHTTP: os.Getenv(prefix+"ALLOW_INSECURE_HTTP") == "true",
			ProxyURL:          os.Getenv(prefix + "PROXY_URL"),
		})
	}
	if len(providers) == 0 {
		return nil, nil
	}
	cache := os.Getenv("SYNTROFIC_TEX_REMOTE_GIT_DIR")
	if bridge := os.Getenv("SYNTROFIC_TEX_GIT_BRIDGE_DIR"); cache == "" && bridge != "" {
		cache = filepath.Join(bridge, "remotes")
	}
	key, err := base64.RawURLEncoding.DecodeString(os.Getenv("SYNTROFIC_TEX_REMOTE_GIT_KEY"))
	if err != nil {
		return nil, fmt.Errorf("decode the remote Git token encryption key")
	}
	return remotesync.New(db, backend, remotesync.Config{
		PublicURL: os.Getenv("SYNTROFIC_TEX_PUBLIC_URL"), CacheDir: cache, TokenKey: key, Providers: providers, HTTPClient: client,
	})
}

func newDropbox(db *sql.DB, projectService *projects.Service, backend *projects.GitProjectBackend, client *http.Client) (*dropboxsync.Service, error) {
	return dropboxsync.New(db, projectService, backend, dropboxsync.Config{
		PublicURL:     os.Getenv("SYNTROFIC_TEX_PUBLIC_URL"),
		AppKey:        os.Getenv("SYNTROFIC_TEX_DROPBOX_APP_KEY"),
		AppSecret:     os.Getenv("SYNTROFIC_TEX_DROPBOX_APP_SECRET"),
		AppName:       os.Getenv("SYNTROFIC_TEX_DROPBOX_APP_NAME"),
		EncryptionKey: os.Getenv("SYNTROFIC_TEX_DROPBOX_ENCRYPTION_KEY"),
		HTTPClient:    client,
	})
}
