package postgres

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
)

const (
	defaultMaxOpenConns    = 16
	defaultMaxIdleConns    = 4
	defaultConnMaxIdleTime = 2 * time.Minute
	defaultConnMaxLifetime = 30 * time.Minute
)

var snapshotImageUUID = regexp.MustCompile(`^(?:[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}|[0-9a-f]{64})$`)

//go:embed migrations/*.sql
var migrations embed.FS

func Open(databaseURL string) (*sql.DB, error) {
	config, err := pgx.ParseConfig(databaseURL)
	if err != nil {
		return nil, errors.New("invalid SYNTROFIC_TEX_DATABASE_URL")
	}
	db := stdlib.OpenDB(*config)
	configurePool(db)
	return db, nil
}

func configurePool(db *sql.DB) {
	maxOpen := envPositiveInt("SYNTROFIC_TEX_DB_MAX_OPEN_CONNS", defaultMaxOpenConns)
	maxIdle := min(envPositiveInt("SYNTROFIC_TEX_DB_MAX_IDLE_CONNS", defaultMaxIdleConns), maxOpen)
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxIdle)
	db.SetConnMaxIdleTime(defaultConnMaxIdleTime)
	db.SetConnMaxLifetime(defaultConnMaxLifetime)
}

func envPositiveInt(name string, fallback int) int {
	raw := os.Getenv(name)
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}

func Migrate(ctx context.Context, db *sql.DB, logger *slog.Logger) error {
	if err := normalizeBaselineVersionTable(ctx, db); err != nil {
		return err
	}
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
	if err := backfillTemplateImageRefs(ctx, db); err != nil {
		return fmt.Errorf("backfill template image references: %w", err)
	}
	logger.Info("PostgreSQL migrations complete", "applied", len(applied))
	return nil
}

// normalizeBaselineVersionTable reconciles databases migrated with historical
// 00001..00050 files against the squashed 00050_baseline_schema.sql.
func normalizeBaselineVersionTable(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(5050505051)`); err != nil {
		return err
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT to_regclass('public.goose_db_version') IS NOT NULL`).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return tx.Commit()
	}
	var maxVersion int64
	var hasV50 bool
	if err := tx.QueryRowContext(ctx, `
		SELECT coalesce(max(version_id), 0),
		       EXISTS (SELECT 1 FROM public.goose_db_version WHERE version_id = 50 AND is_applied)
		  FROM public.goose_db_version
		 WHERE is_applied`).Scan(&maxVersion, &hasV50); err != nil {
		return err
	}
	if maxVersion == 0 {
		return tx.Commit()
	}
	if !hasV50 {
		return fmt.Errorf("PostgreSQL schema at version %d precedes baseline v50; upgrade to v50 before running squashed migrations", maxVersion)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM public.goose_db_version WHERE version_id > 0 AND version_id < 50`); err != nil {
		return err
	}
	return tx.Commit()
}

func backfillTemplateImageRefs(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `SELECT id, source_snapshot FROM syntrofic_tex.templates`)
	if err != nil {
		return err
	}
	type ref struct {
		templateID string
		objectIDs  []string
	}
	var refs []ref
	for rows.Next() {
		var id string
		var snapshot []byte
		if err := rows.Scan(&id, &snapshot); err != nil {
			_ = rows.Close()
			return err
		}
		ids, err := extractSnapshotImageIDs(snapshot)
		if err != nil {
			_ = rows.Close()
			return fmt.Errorf("template %s: %w", id, err)
		}
		if len(ids) > 0 {
			refs = append(refs, ref{templateID: id, objectIDs: ids})
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(refs) == 0 {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, entry := range refs {
		for _, objectID := range entry.objectIDs {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO syntrofic_tex.template_image_refs(template_id, image_object_id)
				SELECT t.id, $2 FROM syntrofic_tex.templates t WHERE t.id = $1
				ON CONFLICT DO NOTHING`, entry.templateID, objectID); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func extractSnapshotImageIDs(data []byte) ([]string, error) {
	if len(data) == 0 {
		return nil, nil
	}
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	var snapshot struct {
		Files []struct {
			Image *struct {
				ObjectID string `json:"object_id"`
			} `json:"image"`
		} `json:"Files"`
	}
	if err := json.NewDecoder(io.LimitReader(reader, 64<<20)).Decode(&snapshot); err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	var ids []string
	for _, file := range snapshot.Files {
		if file.Image == nil || !snapshotImageUUID.MatchString(file.Image.ObjectID) {
			continue
		}
		if _, ok := seen[file.Image.ObjectID]; ok {
			continue
		}
		seen[file.Image.ObjectID] = struct{}{}
		ids = append(ids, file.Image.ObjectID)
	}
	return ids, nil
}
