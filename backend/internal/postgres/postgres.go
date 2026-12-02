package postgres

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
)

//go:embed migrations/*.sql
var migrations embed.FS

func Open(databaseURL string) (*sql.DB, error) {
	config, err := pgx.ParseConfig(databaseURL)
	if err != nil {
		return nil, errors.New("invalid SYNTROFIC_TEX_DATABASE_URL")
	}
	return stdlib.OpenDB(*config), nil
}

func Migrate(ctx context.Context, db *sql.DB, logger *slog.Logger) error {
	files, err := fs.Sub(migrations, "migrations")
	if err != nil {
		return fmt.Errorf("read embedded migrations: %w", err)
	}
	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		return fmt.Errorf("configure migration lock: %w", err)
	}
	// Locally developed modules can land between existing migration versions.
	// Apply independent missing migrations under the same PostgreSQL lock.
	// Pin the version table to the public schema. Unqualified, goose created
	// it in public on first install (before syntrofic_tex existed) but found
	// the empty syntrofic_tex schema first on later runs, which made every
	// re-run of `migrate` fail with SQLSTATE 42P06 (duplicate schema).
	provider, err := goose.NewProvider(goose.DialectPostgres, db, files,
		goose.WithTableName("public.goose_db_version"),
		goose.WithSessionLocker(locker), goose.WithAllowOutofOrder(true), goose.WithLogger(goose.NopLogger()))
	if err != nil {
		return fmt.Errorf("configure Goose: %w", err)
	}
	applied, err := provider.Up(ctx)
	if err != nil {
		var serverError *pgconn.PgError
		if errors.As(err, &serverError) {
			return fmt.Errorf("PostgreSQL migration failed (SQLSTATE %s)", serverError.Code)
		}
		return errors.New("PostgreSQL migration failed. Verify database connectivity and migration privileges")
	}
	logger.Info("PostgreSQL migrations complete", "applied", len(applied))
	return nil
}
