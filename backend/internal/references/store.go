package references

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

func (s *Service) pending(ctx context.Context, name, user, session, state, secret string) error {
	browser := sha256.Sum256([]byte(session))
	digest := sha256.Sum256([]byte(state))
	payload := s.cipher.Seal(nil, nil, []byte(secret), []byte("request:"+name+":"+user+":"+session))
	if _, err := s.db.ExecContext(ctx, `DELETE FROM syntrofic_tex.reference_oauth_requests WHERE expires_at <= CURRENT_TIMESTAMP`); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.reference_oauth_requests
			(user_id, provider, browser, state_hash, payload, expires_at)
		VALUES ($1,$2,$3,$4,$5,CURRENT_TIMESTAMP + interval '10 minutes')
		ON CONFLICT (user_id,provider,browser) DO UPDATE
		SET state_hash=excluded.state_hash, payload=excluded.payload, expires_at=excluded.expires_at`,
		user, name, browser[:], digest[:], payload)
	return err
}

func (s *Service) consume(ctx context.Context, name, user, session, state string) (string, error) {
	browser := sha256.Sum256([]byte(session))
	digest := sha256.Sum256([]byte(state))
	var encoded []byte
	err := s.db.QueryRowContext(ctx, `
		DELETE FROM syntrofic_tex.reference_oauth_requests
		WHERE user_id=$1 AND provider=$2 AND browser=$3 AND state_hash=$4 AND expires_at>CURRENT_TIMESTAMP
		RETURNING payload`, user, name, browser[:], digest[:]).Scan(&encoded)
	if err != nil {
		return "", err
	}
	secret, err := s.cipher.Open(nil, nil, encoded, []byte("request:"+name+":"+user+":"+session))
	return string(secret), err
}

func (s *Service) decode(name, user string, encoded []byte) (account, error) {
	if len(encoded) == 0 || s.cipher == nil {
		return account{}, errReconnect
	}
	data, err := s.cipher.Open(nil, nil, encoded, []byte("account:"+name+":"+user))
	if err != nil {
		return account{}, errReconnect
	}
	var credentials account
	if err := json.Unmarshal(data, &credentials); err != nil || credentials.Key == "" {
		return account{}, errReconnect
	}
	return credentials, nil
}

func (s *Service) encode(name, user string, credentials account) ([]byte, error) {
	data, err := json.Marshal(credentials)
	if err != nil {
		return nil, err
	}
	return s.cipher.Seal(nil, nil, data, []byte("account:"+name+":"+user)), nil
}

const credentialQuery = `SELECT credentials FROM syntrofic_tex.reference_accounts WHERE user_id=$1 AND provider=$2`

func (s *Service) account(ctx context.Context, name, user string) (account, error) {
	var encoded []byte
	err := s.db.QueryRowContext(ctx, credentialQuery, user, name).Scan(&encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return account{}, errReconnect
	}
	if err != nil {
		return account{}, err
	}
	credentials, err := s.decode(name, user, encoded)
	if err != nil {
		return account{}, err
	}
	refresh, ok := s.providers[name].(expiringProvider)
	if !ok || time.Until(credentials.ExpiresAt) > time.Minute {
		return credentials, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return account{}, err
	}
	defer tx.Rollback()
	// Mendeley can rotate its refresh token. One replica must refresh a
	// given account before any other caller reads or replaces that token.
	err = tx.QueryRowContext(ctx, credentialQuery+` FOR UPDATE`, user, name).Scan(&encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return account{}, errReconnect
	}
	if err != nil {
		return account{}, err
	}
	credentials, err = s.decode(name, user, encoded)
	if err != nil || time.Until(credentials.ExpiresAt) > time.Minute {
		return credentials, err
	}
	credentials, err = refresh.refresh(ctx, credentials)
	if err != nil {
		return account{}, err
	}
	encoded, err = s.encode(name, user, credentials)
	if err != nil {
		return account{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE syntrofic_tex.reference_accounts SET credentials=$3 WHERE user_id=$1 AND provider=$2`, user, name, encoded); err != nil {
		return account{}, err
	}
	return credentials, tx.Commit()
}

func (s *Service) connect(ctx context.Context, name, user string, credentials account) error {
	encoded, err := s.encode(name, user, credentials)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var accountID string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM syntrofic_tex.users WHERE id=$1 FOR UPDATE`, user).Scan(&accountID); err != nil {
		return err
	}
	var previous []byte
	err = tx.QueryRowContext(ctx, credentialQuery+` FOR UPDATE`, user, name).Scan(&previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.reference_accounts (user_id,provider,credentials) VALUES ($1,$2,$3)
		ON CONFLICT (user_id,provider) DO UPDATE SET credentials=excluded.credentials`, user, name, encoded); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.revoke(ctx, name, user, previous, credentials.Key)
	return nil
}

func (s *Service) disconnect(ctx context.Context, name, user string) error {
	var previous []byte
	err := s.db.QueryRowContext(ctx, `
		DELETE FROM syntrofic_tex.reference_accounts WHERE user_id=$1 AND provider=$2 RETURNING credentials`,
		user, name).Scan(&previous)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	s.revoke(ctx, name, user, previous, "")
	return nil
}

func (s *Service) revoke(ctx context.Context, name, user string, previous []byte, currentKey string) {
	remote, ok := s.providers[name].(revocableProvider)
	if !ok {
		return
	}
	old, err := s.decode(name, user, previous)
	if err == nil && old.Key != currentKey {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		remote.revoke(ctx, old)
	}
}
