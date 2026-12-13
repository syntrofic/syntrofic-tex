package iam

import (
	"context"
	"database/sql"
	"errors"

	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

const (
	DefaultCompileTimeout = 180
	MaxCompileTimeout     = 600
	MaxCollaborators      = 10000
)

type EffectiveFeatures struct {
	CompileTimeout int  `json:"compileTimeout"`
	Collaborators  int  `json:"collaborators"`
	Versioning     bool `json:"versioning"`
	TrackChanges   bool `json:"trackChanges"`
	SymbolPalette  bool `json:"symbolPalette"`
	GitBridge      bool `json:"gitBridge"`
	Dropbox        bool `json:"dropbox"`
	GitHub         bool `json:"github"`
	GitLab         bool `json:"gitlab"`
	Gitea          bool `json:"gitea"`
	Zotero         bool `json:"zotero"`
	Mendeley       bool `json:"mendeley"`
}

type FeatureOverrides struct {
	CompileTimeout *int  `json:"compileTimeout,omitempty"`
	Collaborators  *int  `json:"collaborators,omitempty"`
	Versioning     *bool `json:"versioning,omitempty"`
	TrackChanges   *bool `json:"trackChanges,omitempty"`
	SymbolPalette  *bool `json:"symbolPalette,omitempty"`
	GitBridge      *bool `json:"gitBridge,omitempty"`
	Dropbox        *bool `json:"dropbox,omitempty"`
	GitHub         *bool `json:"github,omitempty"`
	GitLab         *bool `json:"gitlab,omitempty"`
	Gitea          *bool `json:"gitea,omitempty"`
	Zotero         *bool `json:"zotero,omitempty"`
	Mendeley       *bool `json:"mendeley,omitempty"`
}

func (o FeatureOverrides) Count() int {
	count := 0
	for _, set := range []bool{
		o.CompileTimeout != nil,
		o.Collaborators != nil,
		o.Versioning != nil,
		o.TrackChanges != nil,
		o.SymbolPalette != nil,
		o.GitBridge != nil,
		o.Dropbox != nil,
		o.GitHub != nil,
		o.GitLab != nil,
		o.Gitea != nil,
		o.Zotero != nil,
		o.Mendeley != nil,
	} {
		if set {
			count++
		}
	}
	return count
}

const selectColumns = `compile_timeout,collaborators,versioning,track_changes,symbol_palette,git_bridge,dropbox,github,gitlab,gitea,zotero,mendeley`

func FeaturesForUser(ctx context.Context, q postgres.DBTX, user string, defaultCompileTimeout int) (EffectiveFeatures, error) {
	row := q.QueryRowContext(ctx, `SELECT `+selectColumns+`
		FROM syntrofic_tex.account_feature_overrides WHERE user_id=$1`, user)
	features, err := effective(row, defaultCompileTimeout)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return features, err
}

func FeaturesForProject(ctx context.Context, q postgres.DBTX, project string, defaultCompileTimeout int) (EffectiveFeatures, error) {
	row := q.QueryRowContext(ctx, `SELECT f.compile_timeout,f.collaborators,f.versioning,f.track_changes,f.symbol_palette,f.git_bridge,f.dropbox,f.github,f.gitlab,f.gitea,f.zotero,f.mendeley
		FROM syntrofic_tex.projects p LEFT JOIN syntrofic_tex.account_feature_overrides f ON f.user_id=p.owner_id
		WHERE p.id=$1 AND p.deleted_at IS NULL`, project)
	return effective(row, defaultCompileTimeout)
}

func effective(row *sql.Row, defaultCompileTimeout int) (EffectiveFeatures, error) {
	if defaultCompileTimeout <= 0 {
		defaultCompileTimeout = DefaultCompileTimeout
	}
	features := EffectiveFeatures{
		CompileTimeout: defaultCompileTimeout,
		Collaborators:  -1,
		Versioning:     true,
		TrackChanges:   true,
		SymbolPalette:  true,
		GitBridge:      true,
		Dropbox:        true,
		GitHub:         true,
		GitLab:         true,
		Gitea:          true,
		Zotero:         true,
		Mendeley:       true,
	}
	var timeout, collaborators sql.NullInt32
	var versioning, tracking, symbolPalette, gitBridge, dropbox, github, gitlab, gitea, zotero, mendeley sql.NullBool
	if err := row.Scan(&timeout, &collaborators, &versioning, &tracking, &symbolPalette, &gitBridge, &dropbox, &github, &gitlab, &gitea, &zotero, &mendeley); err != nil {
		return features, err
	}
	if timeout.Valid {
		features.CompileTimeout = int(timeout.Int32)
	}
	if collaborators.Valid {
		features.Collaborators = int(collaborators.Int32)
	}
	for _, flag := range []struct {
		src sql.NullBool
		dst *bool
	}{
		{versioning, &features.Versioning},
		{tracking, &features.TrackChanges},
		{symbolPalette, &features.SymbolPalette},
		{gitBridge, &features.GitBridge},
		{dropbox, &features.Dropbox},
		{github, &features.GitHub},
		{gitlab, &features.GitLab},
		{gitea, &features.Gitea},
		{zotero, &features.Zotero},
		{mendeley, &features.Mendeley},
	} {
		if flag.src.Valid {
			*flag.dst = flag.src.Bool
		}
	}
	return features, nil
}

func UpdateFeatureOverrides(ctx context.Context, tx *sql.Tx, user string, o FeatureOverrides) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.account_feature_overrides AS f
		(user_id,`+selectColumns+`) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
		ON CONFLICT (user_id) DO UPDATE SET
		compile_timeout=coalesce(EXCLUDED.compile_timeout,f.compile_timeout),
		collaborators=coalesce(EXCLUDED.collaborators,f.collaborators),
		versioning=coalesce(EXCLUDED.versioning,f.versioning),
		track_changes=coalesce(EXCLUDED.track_changes,f.track_changes),
		symbol_palette=coalesce(EXCLUDED.symbol_palette,f.symbol_palette),
		git_bridge=coalesce(EXCLUDED.git_bridge,f.git_bridge),
		dropbox=coalesce(EXCLUDED.dropbox,f.dropbox),
		github=coalesce(EXCLUDED.github,f.github),
		gitlab=coalesce(EXCLUDED.gitlab,f.gitlab),
		gitea=coalesce(EXCLUDED.gitea,f.gitea),
		zotero=coalesce(EXCLUDED.zotero,f.zotero),
		mendeley=coalesce(EXCLUDED.mendeley,f.mendeley)`,
		user, o.CompileTimeout, o.Collaborators, o.Versioning, o.TrackChanges, o.SymbolPalette,
		o.GitBridge, o.Dropbox, o.GitHub, o.GitLab, o.Gitea, o.Zotero, o.Mendeley)
	return err
}

func ImportFeatureOverrides(ctx context.Context, tx *sql.Tx, user string, o FeatureOverrides) error {
	if o.Count() == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.account_feature_overrides AS f
		(user_id,`+selectColumns+`) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
		ON CONFLICT (user_id) DO UPDATE SET
		compile_timeout=coalesce(f.compile_timeout,EXCLUDED.compile_timeout),
		collaborators=coalesce(f.collaborators,EXCLUDED.collaborators),
		versioning=coalesce(f.versioning,EXCLUDED.versioning),
		track_changes=coalesce(f.track_changes,EXCLUDED.track_changes),
		symbol_palette=coalesce(f.symbol_palette,EXCLUDED.symbol_palette),
		git_bridge=coalesce(f.git_bridge,EXCLUDED.git_bridge),
		dropbox=coalesce(f.dropbox,EXCLUDED.dropbox),
		github=coalesce(f.github,EXCLUDED.github),
		gitlab=coalesce(f.gitlab,EXCLUDED.gitlab),
		gitea=coalesce(f.gitea,EXCLUDED.gitea),
		zotero=coalesce(f.zotero,EXCLUDED.zotero),
		mendeley=coalesce(f.mendeley,EXCLUDED.mendeley)`,
		user, o.CompileTimeout, o.Collaborators, o.Versioning, o.TrackChanges, o.SymbolPalette,
		o.GitBridge, o.Dropbox, o.GitHub, o.GitLab, o.Gitea, o.Zotero, o.Mendeley)
	return err
}
