package remotesync

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/gitbridge"
	"golang.org/x/oauth2"
)

type credential struct {
	Token oauth2.Token `json:"token"`
	Login string       `json:"login"`
}

func secureValue() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

func (s *Service) startOAuth(ctx context.Context, p *provider, user, session string) (string, error) {
	if session == "" {
		return "", gitbridge.ErrForbidden
	}
	state, err := secureValue()
	if err != nil {
		return "", err
	}
	verifier, err := secureValue()
	if err != nil {
		return "", err
	}
	stateHash, sessionHash := sha256.Sum256([]byte(state)), sha256.Sum256([]byte(session))
	_, err = s.db.ExecContext(ctx, `WITH expired AS (DELETE FROM syntrofic_tex.remote_git_authorizations WHERE expires_at <= CURRENT_TIMESTAMP)
	INSERT INTO syntrofic_tex.remote_git_authorizations (state_hash,provider,user_id,session_hash,verifier,expires_at)
	VALUES ($1,$2,$3,$4,$5,CURRENT_TIMESTAMP+interval '10 minutes')`, stateHash[:], p.name, user, sessionHash[:], verifier)
	if err != nil {
		return "", err
	}
	return p.oauth.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier)), nil
}

func (s *Service) completeOAuth(ctx context.Context, p *provider, user, session, state, code string) error {
	if session == "" || state == "" || code == "" || len(code) > 2048 {
		return gitbridge.ErrForbidden
	}
	stateHash, sessionHash := sha256.Sum256([]byte(state)), sha256.Sum256([]byte(session))
	var verifier string
	err := s.db.QueryRowContext(ctx, `DELETE FROM syntrofic_tex.remote_git_authorizations WHERE state_hash=$1 AND provider=$2
	AND user_id=$3 AND session_hash=$4 AND expires_at>CURRENT_TIMESTAMP RETURNING verifier`, stateHash[:], p.name, user, sessionHash[:]).Scan(&verifier)
	if errors.Is(err, sql.ErrNoRows) {
		return gitbridge.ErrForbidden
	}
	if err != nil {
		return err
	}
	token, err := p.oauth.Exchange(context.WithValue(ctx, oauth2.HTTPClient, s.client(p)), code, oauth2.VerifierOption(verifier))
	if err != nil || !token.Valid() {
		return errUnauthenticated
	}
	login, err := s.getIdentity(ctx, p, token.AccessToken)
	if err != nil {
		return err
	}
	return s.storeToken(ctx, s.db, p.name, user, credential{Token: *token, Login: login})
}

type execSQL interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}
type querySQL interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (s *Service) storeToken(ctx context.Context, db execSQL, p, user string, creds credential) error {
	raw, err := json.Marshal(creds)
	if err != nil {
		return err
	}
	nonce := make([]byte, s.cipher.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	sealed := s.cipher.Seal(nonce, nonce, raw, []byte(p+"\x00"+user))
	_, err = db.ExecContext(ctx, `INSERT INTO syntrofic_tex.remote_git_credentials (provider,user_id,sealed) VALUES ($1,$2,$3)
	ON CONFLICT (provider,user_id) DO UPDATE SET sealed=EXCLUDED.sealed`, p, user, sealed)
	return err
}

func (s *Service) readToken(ctx context.Context, db querySQL, p, user string, locked bool) (credential, error) {
	var result credential
	var sealed []byte
	query := `SELECT sealed FROM syntrofic_tex.remote_git_credentials WHERE provider=$1 AND user_id=$2`
	if locked {
		query += ` FOR UPDATE`
	}
	err := db.QueryRowContext(ctx, query, p, user).Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return result, errUnauthenticated
	}
	if err != nil {
		return result, err
	}
	size := s.cipher.NonceSize()
	if len(sealed) < size {
		return result, errUnauthenticated
	}
	plaintext, err := s.cipher.Open(nil, sealed[:size], sealed[size:], []byte(p+"\x00"+user))
	if err != nil {
		return result, errUnauthenticated
	}
	if json.Unmarshal(plaintext, &result) != nil || result.Login == "" {
		return result, errUnauthenticated
	}
	return result, nil
}

func (s *Service) credentials(ctx context.Context, p *provider, user string) (credential, error) {
	current, err := s.readToken(ctx, s.db, p.name, user, false)
	if err != nil || current.Token.Valid() {
		return current, err
	}
	if current.Token.RefreshToken == "" {
		return credential{}, errUnauthenticated
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return credential{}, err
	}
	defer tx.Rollback()
	current, err = s.readToken(ctx, tx, p.name, user, true)
	if err != nil || current.Token.Valid() {
		return current, err
	}
	token, err := p.oauth.TokenSource(context.WithValue(ctx, oauth2.HTTPClient, s.client(p)), &current.Token).Token()
	if err != nil || !token.Valid() {
		return credential{}, errUnauthenticated
	}
	current.Token = *token
	if err := s.storeToken(ctx, tx, p.name, user, current); err != nil {
		return credential{}, err
	}
	if err := tx.Commit(); err != nil {
		return credential{}, err
	}
	return current, nil
}

type linkState struct {
	Repository       string  `json:"repoFullName,omitempty"`
	Status           string  `json:"mergeStatus"`
	ConflictBranch   *string `json:"unmergedBranchName"`
	OwnerEmail       string  `json:"ownerEmail,omitempty"`
	Branch           string  `json:"-"`
	Commit           string  `json:"-"`
	Revision         int64   `json:"-"`
	ConflictCommit   string  `json:"-"`
	ConflictRevision int64   `json:"-"`
}

func readLink(ctx context.Context, db querySQL, provider, project string) (linkState, error) {
	var state linkState
	err := db.QueryRowContext(ctx, `SELECT repository,branch,coalesce(sync_commit,''),sync_revision,merge_status,
	conflict_branch,coalesce(conflict_commit,''),coalesce(conflict_revision,0)
	FROM syntrofic_tex.remote_git_projects WHERE provider=$1 AND project_id=$2`, provider, project).
		Scan(&state.Repository, &state.Branch, &state.Commit, &state.Revision, &state.Status, &state.ConflictBranch, &state.ConflictCommit, &state.ConflictRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return state, errNotLinked
	}
	return state, err
}

func saveLink(ctx context.Context, db execSQL, provider, project string, state linkState, create bool) error {
	conflict := ""
	if state.ConflictBranch != nil {
		conflict = *state.ConflictBranch
	}
	predicate := `ON CONFLICT (provider,project_id) DO UPDATE SET sync_commit=EXCLUDED.sync_commit,sync_revision=EXCLUDED.sync_revision,
		merge_status=EXCLUDED.merge_status,conflict_branch=EXCLUDED.conflict_branch,conflict_commit=EXCLUDED.conflict_commit,conflict_revision=EXCLUDED.conflict_revision`
	if create {
		predicate = `ON CONFLICT (provider,project_id) DO NOTHING`
	}
	result, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.remote_git_projects (provider,project_id,repository,branch,sync_commit,sync_revision,merge_status,conflict_branch,conflict_commit,conflict_revision)
	VALUES ($1,$2,$3,$4,NULLIF($5,''),$6,$7,NULLIF($8,''),NULLIF($9,''),NULLIF($10,0)) `+predicate,
		provider, project, state.Repository, state.Branch, state.Commit, state.Revision, state.Status, conflict, state.ConflictCommit, state.ConflictRevision)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil {
		return err
	} else if count != 1 {
		return gitbridge.ErrConflict
	}
	return nil
}

func (s *Service) lock(ctx context.Context, provider, id string) (func(), error) {
	return lockProject(ctx, s.db, provider, id)
}

func lockProject(ctx context.Context, db *sql.DB, provider, id string) (func(), error) {
	lease, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	key := provider + ":" + id
	if _, err := lease.ExecContext(ctx, `SELECT pg_advisory_lock(hashtextextended($1,350709))`, key); err != nil {
		_ = lease.Raw(func(any) error { return driver.ErrBadConn })
		_ = lease.Close()
		return nil, err
	}
	return func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := lease.ExecContext(cleanup, `SELECT pg_advisory_unlock(hashtextextended($1,350709))`, key); err != nil {
			_ = lease.Raw(func(any) error { return driver.ErrBadConn })
		}
		_ = lease.Close()
	}, nil
}
