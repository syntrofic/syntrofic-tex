// Package dropboxsync connects the original Dropbox integration to App Folder
// access, encrypted account state and durable PostgreSQL synchronization.
package dropboxsync

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/integrations"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

const callbackPath = "/user/dropbox/oauth/callback"

var (
	errUnlinked      = errors.New("Dropbox account is not linked")
	errAuthRevoked   = errors.New("Dropbox authorization was revoked")
	errConflict      = errors.New("Dropbox account is already linked")
	errFilesConflict = errors.New("Dropbox and project files changed independently")
	errState         = errors.New("invalid Dropbox authorization state")
	errRemote        = errors.New("Dropbox is unavailable")
	errLimit         = errors.New("Dropbox data exceeds the synchronization size limit")
)

type Config struct {
	PublicURL     string
	AppKey        string
	AppSecret     string
	AppName       string
	EncryptionKey string
	HTTPClient    *http.Client
}

type Service struct {
	db       *sql.DB
	projects *projects.Service
	backend  *projects.GitProjectBackend
	cipher   *kernel.SecretBox
	provider *provider
	appName  string
}

func New(db *sql.DB, projectService *projects.Service, backend *projects.GitProjectBackend, config Config) (*Service, error) {
	if config.AppKey == "" && config.AppSecret == "" {
		return nil, nil
	}
	if db == nil || projectService == nil || backend == nil || config.AppKey == "" || config.AppSecret == "" {
		return nil, errors.New("Dropbox requires project storage, an app key and an app secret")
	}
	aead, err := kernel.NewSecretBoxFromBase64(config.EncryptionKey)
	if err != nil {
		return nil, errors.New("Dropbox requires a 32-byte base64url encryption key")
	}
	public, err := httpapp.PublicOrigin(config.PublicURL)
	if err != nil {
		if errors.Is(err, httpapp.ErrInsecureOrigin) {
			return nil, errors.New("Dropbox callbacks require HTTPS outside loopback")
		}
		return nil, errors.New("Dropbox requires the site's public origin for OAuth callbacks")
	}
	client := integrations.NoRedirectClient(config.HTTPClient, 20*time.Second)
	name := strings.TrimSpace(config.AppName)
	if name == "" {
		name = "Syntrofic TeX"
	}
	p := newProvider(client, config.AppKey, config.AppSecret, public+callbackPath)
	return &Service{db: db, projects: projectService, backend: backend, cipher: aead, provider: p, appName: name}, nil
}

func (s *Service) AppName() string { return s.appName }

func nonce() string {
	value, _ := integrations.Nonce(32)
	return value
}

func (s *Service) Linked(ctx context.Context, userID string) (bool, error) {
	return IsUserLinked(ctx, s.db, userID)
}

// IsUserLinked reports whether userID has linked a Dropbox account.
func IsUserLinked(ctx context.Context, q postgres.DBTX, userID string) (bool, error) {
	var linked bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM syntrofic_tex.dropbox_accounts WHERE user_id=$1)`, userID).Scan(&linked)
	return linked, err
}

// RevokeUserCredentialsTx deletes linked Dropbox credentials on suspension or feature disable.
func RevokeUserCredentialsTx(ctx context.Context, tx *sql.Tx, userID string, patch iam.FeatureOverrides, fullSuspend bool) error {
	if !fullSuspend && (patch.Dropbox == nil || *patch.Dropbox) {
		return nil
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.dropbox_accounts WHERE user_id=$1`, userID)
	return err
}

func (s *Service) authorize(ctx context.Context, userID, session string) (string, error) {
	state, verifier := nonce(), nonce()
	_, err := s.db.ExecContext(ctx, `
		WITH expired AS (DELETE FROM syntrofic_tex.dropbox_flows WHERE expires_at<=now())
		INSERT INTO syntrofic_tex.dropbox_flows (state_hash,user_id,session_hash,verifier,expires_at)
		VALUES ($1,$2,$3,$4,now()+interval '10 minutes')`,
		integrations.SHA256Bytes(state), userID, integrations.SHA256Bytes(session), verifier)
	if err != nil {
		return "", err
	}
	return s.provider.authorize(state, verifier), nil
}

func (s *Service) consumeFlow(ctx context.Context, userID, session, state string) (string, error) {
	if len(state) != 43 {
		return "", errState
	}
	var verifier string
	err := s.db.QueryRowContext(ctx, `
		DELETE FROM syntrofic_tex.dropbox_flows
		 WHERE state_hash=$1 AND user_id=$2 AND session_hash=$3 AND expires_at>now()
		 RETURNING verifier`, integrations.SHA256Bytes(state), userID, integrations.SHA256Bytes(session)).Scan(&verifier)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errState
	}
	return verifier, err
}

func (s *Service) link(ctx context.Context, userID, code, verifier string) error {
	token, err := s.provider.exchange(ctx, code, verifier)
	if err != nil {
		return err
	}
	encrypted := s.encrypt(userID, token.AccountID, token.Refresh)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.dropbox_accounts (user_id,account_id,refresh_token,link_id)
		VALUES ($1,$2,$3,$4)`, userID, token.AccountID, encrypted, nonce())
	if postgres.IsUniqueViolation(err) {
		return errConflict
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.dropbox_jobs (user_id) VALUES ($1)`, userID)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) encrypt(userID, accountID, token string) []byte {
	return s.cipher.Seal([]byte(token), []byte(userID+"\x00"+accountID))
}

func (s *Service) decrypt(userID, accountID string, token []byte) (string, error) {
	raw, err := s.cipher.Open(token, []byte(userID+"\x00"+accountID))
	if err != nil {
		return "", errUnlinked
	}
	return string(raw), nil
}

type connection struct {
	UserID string
	LinkID string
	Token  string
}

func (s *Service) access(ctx context.Context, userID string) (connection, error) {
	link := connection{UserID: userID}
	var accountID string
	var encrypted []byte
	err := s.db.QueryRowContext(ctx, `SELECT account_id,refresh_token,link_id FROM syntrofic_tex.dropbox_accounts WHERE user_id=$1`, userID).
		Scan(&accountID, &encrypted, &link.LinkID)
	if errors.Is(err, sql.ErrNoRows) {
		return link, errUnlinked
	}
	if err != nil {
		return link, err
	}
	refresh, err := s.decrypt(userID, accountID, encrypted)
	if err != nil {
		return link, err
	}
	credential, err := s.provider.refresh(ctx, refresh)
	if err != nil {
		return link, err
	}
	if credential.Refresh != "" && credential.Refresh != refresh {
		_, err = s.db.ExecContext(ctx, `
			UPDATE syntrofic_tex.dropbox_accounts SET refresh_token=$3
			 WHERE user_id=$1 AND refresh_token=$2 AND link_id=$4`, userID, encrypted, s.encrypt(userID, accountID, credential.Refresh), link.LinkID)
	}
	link.Token = credential.Access
	return link, err
}

func lockAccount(ctx context.Context, db postgres.DBTX, link connection) error {
	var userID string
	err := db.QueryRowContext(ctx, `SELECT user_id FROM syntrofic_tex.dropbox_accounts
		WHERE user_id=$1 AND link_id=$2 FOR KEY SHARE`, link.UserID, link.LinkID).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return errUnlinked
	}
	return err
}

func (s *Service) unlink(ctx context.Context, userID string) error {
	var accountID string
	var encrypted []byte
	err := s.db.QueryRowContext(ctx, `
		DELETE FROM syntrofic_tex.dropbox_accounts WHERE user_id=$1 RETURNING account_id,refresh_token`, userID).Scan(&accountID, &encrypted)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	refresh, err := s.decrypt(userID, accountID, encrypted)
	if err != nil {
		return nil
	}
	// Grant revocation is best-effort after local account, state and queued work
	// have been removed. The Dropbox files stay in the user's app folder.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if credential, err := s.provider.refresh(ctx, refresh); err == nil {
		_ = s.provider.revoke(ctx, credential.Access)
	}
	return nil
}

type Flash struct {
	Key     string
	Detail  string
	Success bool
}

func (s *Service) TakeFlash(ctx context.Context, userID string) (Flash, error) {
	var f Flash
	err := s.db.QueryRowContext(ctx, `
		DELETE FROM syntrofic_tex.dropbox_flash WHERE user_id=$1 AND expires_at>now()
		 RETURNING message_key,detail,success`, userID).Scan(&f.Key, &f.Detail, &f.Success)
	if errors.Is(err, sql.ErrNoRows) {
		return Flash{}, nil
	}
	return f, err
}

func (s *Service) setFlash(ctx context.Context, userID, key, detail string, success bool) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.dropbox_flash (user_id,message_key,detail,success,expires_at)
		VALUES ($1,$2,$3,$4,now()+interval '5 minutes')
		ON CONFLICT (user_id) DO UPDATE SET message_key=excluded.message_key,detail=excluded.detail,
		 success=excluded.success,expires_at=excluded.expires_at`, userID, key, detail, success)
	return err
}
