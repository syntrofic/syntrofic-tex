package references

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/integrations"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

const (
	Zotero   = "zotero"
	Mendeley = "mendeley"

	maxCredentialReply = 64 << 10
	maxBibliography    = 50 << 20
	maxPages           = 1000
)

var (
	errReconnect   = errors.New("reference account must be linked again")
	errRateLimited = errors.New("reference provider rate limited")
	errRemote      = errors.New("reference provider is unavailable")
	errTooLarge    = errors.New("reference export is too large")
)

type OAuthClient struct {
	ID     string
	Secret string
}

type Config struct {
	PublicURL     string
	EncryptionKey string
	Zotero        OAuthClient
	Mendeley      OAuthClient
	HTTPClient    *http.Client
}

type userRateWindow struct {
	started time.Time
	used    int
}

type Service struct {
	db           *sql.DB
	projects     *projects.Service
	cipher       *kernel.SecretBox
	providers    map[string]provider
	fileSources  fileSources
	userLimitsMu sync.Mutex
	userLimits   map[string]userRateWindow
}

type provider interface {
	start(context.Context) (state, requestSecret, redirect string, err error)
	complete(context.Context, string, string, string) (account, error)
	groups(context.Context, account) ([]group, error)
	export(context.Context, account, string, string) ([]byte, error)
}

type expiringProvider interface {
	refresh(context.Context, account) (account, error)
}

type revocableProvider interface {
	revoke(context.Context, account)
}

type account struct {
	Key       string    `json:"key"`
	RemoteID  string    `json:"remoteId,omitempty"`
	Refresh   string    `json:"refresh,omitempty"`
	ExpiresAt time.Time `json:"expiresAt,omitempty"`
}

type group struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func New(db *sql.DB, projectService *projects.Service, config Config) (*Service, error) {
	if db == nil || projectService == nil {
		return nil, errors.New("reference integrations require PostgreSQL and the project service")
	}
	s := &Service{db: db, projects: projectService, providers: make(map[string]provider)}
	zotero := config.Zotero.ID != "" || config.Zotero.Secret != ""
	mendeley := config.Mendeley.ID != "" || config.Mendeley.Secret != ""
	if !zotero && !mendeley {
		return s, nil
	}
	if zotero && (config.Zotero.ID == "" || config.Zotero.Secret == "") ||
		mendeley && (config.Mendeley.ID == "" || config.Mendeley.Secret == "") {
		return nil, errors.New("reference integrations need a client ID and secret for each enabled provider")
	}
	box, err := kernel.NewSecretBoxFromBase64(config.EncryptionKey)
	if err != nil {
		return nil, errors.New("reference integrations need a 32-byte base64url encryption key")
	}
	s.cipher = box
	public, err := httpapp.PublicOrigin(config.PublicURL)
	if err != nil {
		if errors.Is(err, httpapp.ErrInsecureOrigin) {
			return nil, errors.New("reference OAuth callbacks require HTTPS outside loopback")
		}
		return nil, errors.New("reference integrations need a public origin for OAuth callbacks")
	}
	client := integrations.NoRedirectClient(config.HTTPClient, 15*time.Second)
	if zotero {
		s.providers[Zotero] = newZotero(client, config.Zotero, public+"/user/zotero/oauth/callback")
	}
	if mendeley {
		s.providers[Mendeley] = newMendeley(client, config.Mendeley, public+"/user/mendeley/oauth/callback")
	}
	return s, nil
}

func (s *Service) Enabled(name string) bool {
	return s != nil && s.providers[name] != nil
}

// Linked gives the settings page and editor flags only. Provider credentials
// never reach browser bootstrap or project file metadata.
func (s *Service) Linked(ctx context.Context, user string) (map[string]bool, error) {
	if s == nil || len(s.providers) == 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT provider FROM syntrofic_tex.reference_accounts WHERE user_id=$1`, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	linked := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		if s.Enabled(name) {
			linked[name] = true
		}
	}
	return linked, rows.Err()
}

// ListLinkedProviders returns the reference provider names linked by userID.
func ListLinkedProviders(ctx context.Context, q postgres.DBTX, userID string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT provider FROM syntrofic_tex.reference_accounts WHERE user_id=$1`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var providers []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		providers = append(providers, p)
	}
	return providers, rows.Err()
}

// RevokeUserCredentialsTx removes reference provider credentials on suspension or feature disable.
func RevokeUserCredentialsTx(ctx context.Context, tx *sql.Tx, userID string, patch iam.FeatureOverrides, fullSuspend bool) error {
	if fullSuspend {
		_, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.reference_accounts WHERE user_id=$1`, userID)
		return err
	}
	for _, ref := range []struct {
		flag     *bool
		provider string
	}{
		{patch.Zotero, Zotero},
		{patch.Mendeley, Mendeley},
	} {
		if ref.flag != nil && !*ref.flag {
			if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.reference_accounts WHERE user_id=$1 AND provider=$2`, userID, ref.provider); err != nil {
				return err
			}
		}
	}
	return nil
}
