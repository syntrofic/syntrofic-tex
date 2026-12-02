package accountfeatures

import (
	"context"
	"database/sql"
	"errors"
)

const MaxCompileTimeout = 600

type Effective struct {
	CompileTimeout int  `json:"compileTimeout"`
	Versioning     bool `json:"versioning"`
	TrackChanges   bool `json:"trackChanges"`
}

type Overrides struct {
	CompileTimeout *int  `json:"compileTimeout,omitempty"`
	Versioning     *bool `json:"versioning,omitempty"`
	TrackChanges   *bool `json:"trackChanges,omitempty"`
}

func (o Overrides) Count() int {
	count := 0
	if o.CompileTimeout != nil {
		count++
	}
	if o.Versioning != nil {
		count++
	}
	if o.TrackChanges != nil {
		count++
	}
	return count
}

type Queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func ForUser(ctx context.Context, q Queryer, user string, defaultCompileTimeout int) (Effective, error) {
	row := q.QueryRowContext(ctx, `SELECT compile_timeout,versioning,track_changes
		FROM syntrofic_tex.account_feature_overrides WHERE user_id=$1`, user)
	features, err := effective(row, defaultCompileTimeout)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return features, err
}

func ForProject(ctx context.Context, q Queryer, project string, defaultCompileTimeout int) (Effective, error) {
	row := q.QueryRowContext(ctx, `SELECT f.compile_timeout,f.versioning,f.track_changes
		FROM syntrofic_tex.projects p LEFT JOIN syntrofic_tex.account_feature_overrides f ON f.user_id=p.owner_id
		WHERE p.id=$1 AND p.deleted_at IS NULL`, project)
	return effective(row, defaultCompileTimeout)
}

func effective(row *sql.Row, defaultCompileTimeout int) (Effective, error) {
	features := Effective{CompileTimeout: defaultCompileTimeout, Versioning: true, TrackChanges: true}
	var timeout sql.NullInt32
	var versioning, tracking sql.NullBool
	if err := row.Scan(&timeout, &versioning, &tracking); err != nil {
		return features, err
	}
	if timeout.Valid {
		features.CompileTimeout = int(timeout.Int32)
	}
	if versioning.Valid {
		features.Versioning = versioning.Bool
	}
	if tracking.Valid {
		features.TrackChanges = tracking.Bool
	}
	return features, nil
}

func Update(ctx context.Context, tx *sql.Tx, user string, o Overrides) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.account_feature_overrides AS f
		(user_id,compile_timeout,versioning,track_changes) VALUES($1,$2,$3,$4)
		ON CONFLICT (user_id) DO UPDATE SET compile_timeout=coalesce(EXCLUDED.compile_timeout,f.compile_timeout),
		versioning=coalesce(EXCLUDED.versioning,f.versioning),track_changes=coalesce(EXCLUDED.track_changes,f.track_changes)`,
		user, o.CompileTimeout, o.Versioning, o.TrackChanges)
	return err
}

func Import(ctx context.Context, tx *sql.Tx, user string, o Overrides) error {
	if o.Count() == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.account_feature_overrides AS f
		(user_id,compile_timeout,versioning,track_changes) VALUES($1,$2,$3,$4)
		ON CONFLICT (user_id) DO UPDATE SET compile_timeout=coalesce(f.compile_timeout,EXCLUDED.compile_timeout),
		versioning=coalesce(f.versioning,EXCLUDED.versioning),track_changes=coalesce(f.track_changes,EXCLUDED.track_changes)`,
		user, o.CompileTimeout, o.Versioning, o.TrackChanges)
	return err
}
