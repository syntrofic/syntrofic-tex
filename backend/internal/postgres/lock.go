package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"time"
)

// AcquireAdvisoryLock obtains a PostgreSQL session advisory lock on a dedicated
// connection keyed by (key, seed) and returns its release function.
func AcquireAdvisoryLock(ctx context.Context, db *sql.DB, key string, seed int64) (func(), error) {
	lease, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := lease.ExecContext(ctx, `SELECT pg_advisory_lock(hashtextextended($1,$2))`, key, seed); err != nil {
		_ = lease.Raw(func(any) error { return driver.ErrBadConn })
		_ = lease.Close()
		return nil, err
	}
	return func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := lease.ExecContext(cleanup, `SELECT pg_advisory_unlock(hashtextextended($1,$2))`, key, seed); err != nil {
			_ = lease.Raw(func(any) error { return driver.ErrBadConn })
		}
		_ = lease.Close()
	}, nil
}

// AcquireAdvisoryTxLock acquires a transaction-scoped advisory lock in tx.
func AcquireAdvisoryTxLock(ctx context.Context, tx *sql.Tx, key string, seed int64) error {
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,$2))`, key, seed)
	return err
}

// SetLocal sets a transaction-local PostgreSQL setting using set_config(..., true).
func SetLocal(ctx context.Context, tx *sql.Tx, key, value string) error {
	_, err := tx.ExecContext(ctx, `SELECT set_config($1, $2, true)`, key, value)
	return err
}
