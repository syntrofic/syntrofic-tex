package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"

	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

type userFeatures struct {
	accountfeatures.Effective
}

func (s *Service) userFeatures(ctx context.Context, q postgres.DBTX, id string) (userFeatures, error) {
	timeout := accountfeatures.DefaultCompileTimeout
	if s.config.Projects != nil {
		timeout = s.config.Projects.CompileProfiles().CompileTimeoutSeconds()
	}
	features, err := accountfeatures.ForUser(ctx, q, id, timeout)
	return userFeatures{Effective: features}, err
}

type parsedUserUpdate struct {
	features  accountfeatures.Overrides
	ai        *bool
	suspended *bool
}

func parseUserUpdate(body map[string]json.RawMessage) (parsedUserUpdate, error) {
	var parsed parsedUserUpdate
	if len(body) == 0 {
		return parsed, errBadRequest
	}
	for key, raw := range body {
		if key == "suspended" {
			var flag *bool
			if err := json.Unmarshal(raw, &flag); err != nil || flag == nil {
				return parsed, errBadRequest
			}
			parsed.suspended = flag
			continue
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil || len(fields) == 0 {
			return parsed, errBadRequest
		}
		switch key {
		case "features":
			patch, err := readFeatureUpdate(fields)
			if err != nil {
				return parsed, err
			}
			parsed.features = patch
		case "aiFeatures":
			if len(fields) != 1 || json.Unmarshal(fields["enabled"], &parsed.ai) != nil || parsed.ai == nil {
				return parsed, errBadRequest
			}
		default:
			return parsed, errBadRequest
		}
	}
	return parsed, nil
}

func (s *Service) updateUserHTTP(w http.ResponseWriter, r *http.Request, actor auth.User) (any, error) {
	body, err := httpapp.DecodeJSON[map[string]json.RawMessage](w, r, 4096)
	if err != nil {
		return nil, errBadRequest
	}
	parsed, err := parseUserUpdate(body)
	if err != nil {
		return nil, err
	}
	return s.updateUserFeatures(r.Context(), actor, r.PathValue("userId"), parsed.features, parsed.ai, parsed.suspended)
}

func readFeatureUpdate(fields map[string]json.RawMessage) (accountfeatures.Overrides, error) {
	var features accountfeatures.Overrides
	for name, raw := range fields {
		var target any
		switch name {
		case "compileTimeout":
			target = &features.CompileTimeout
		case "collaborators":
			target = &features.Collaborators
		case "versioning":
			target = &features.Versioning
		case "trackChanges":
			target = &features.TrackChanges
		case "symbolPalette":
			target = &features.SymbolPalette
		case "gitBridge":
			target = &features.GitBridge
		case "dropbox":
			target = &features.Dropbox
		case "github":
			target = &features.GitHub
		case "gitlab":
			target = &features.GitLab
		case "gitea":
			target = &features.Gitea
		case "zotero":
			target = &features.Zotero
		case "mendeley":
			target = &features.Mendeley
		default:
			return features, errBadRequest
		}
		if err := json.Unmarshal(raw, target); err != nil {
			return features, errBadRequest
		}
	}
	if features.Count() != len(fields) ||
		(features.CompileTimeout != nil && (*features.CompileTimeout < 1 || *features.CompileTimeout > accountfeatures.MaxCompileTimeout)) ||
		(features.Collaborators != nil && *features.Collaborators != -1 && (*features.Collaborators < 1 || *features.Collaborators > accountfeatures.MaxCollaborators)) {
		return features, errBadRequest
	}
	return features, nil
}

func (s *Service) updateUserFeatures(ctx context.Context, actor auth.User, id string, patch accountfeatures.Overrides, ai, suspended *bool) (any, error) {
	changeFeatures := patch.Count() > 0
	if actor.ID == id {
		if suspended != nil {
			return nil, errBadRequest
		}
		if changeFeatures {
			return nil, errOwnFeatures
		}
		return nil, errOwnAI
	}
	result := map[string]any{}
	err := s.changeUser(ctx, id, func(tx *sql.Tx) error {
		if changeFeatures {
			if err := accountfeatures.Update(ctx, tx, id, patch); err != nil {
				return err
			}
			if err := revokeDisabledIntegrationCredentials(ctx, tx, id, patch); err != nil {
				return err
			}
			features, err := s.userFeatures(ctx, tx, id)
			if err != nil {
				return err
			}
			result["features"] = features
			if err := auditAction(ctx, tx, actor, "user", id, "change-features", patch); err != nil {
				return err
			}
		}
		if ai != nil {
			if err := updateAI(ctx, tx, actor, id, *ai); err != nil {
				return err
			}
			result["aiFeatures"] = aiSetting{Enabled: *ai}
		}
		if suspended != nil {
			if err := updateSuspended(ctx, tx, actor, id, *suspended); err != nil {
				return err
			}
			result["suspended"] = *suspended
		}
		return nil
	})
	return result, err
}

func updateSuspended(ctx context.Context, tx *sql.Tx, actor auth.User, id string, suspended bool) error {
	var previous bool
	if err := tx.QueryRowContext(ctx, `SELECT suspended FROM syntrofic_tex.users WHERE id=$1`, id).Scan(&previous); err != nil {
		return err
	}
	if previous == suspended {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE syntrofic_tex.users SET suspended=$2, updated_at=CURRENT_TIMESTAMP WHERE id=$1`, id, suspended); err != nil {
		return err
	}
	operation := "unsuspend-user"
	if suspended {
		operation = "suspend-user"
		for _, query := range []string{
			`DELETE FROM syntrofic_tex.sessions WHERE user_id=$1`,
			`DELETE FROM syntrofic_tex.dropbox_accounts WHERE user_id=$1`,
			`DELETE FROM syntrofic_tex.remote_git_credentials WHERE user_id=$1`,
			`DELETE FROM syntrofic_tex.reference_accounts WHERE user_id=$1`,
			`DELETE FROM syntrofic_tex.git_access_tokens WHERE user_id=$1`,
		} {
			if _, err := tx.ExecContext(ctx, query, id); err != nil {
				return err
			}
		}
	}
	return auditAction(ctx, tx, actor, "user", id, operation, nil)
}

func revokeDisabledIntegrationCredentials(ctx context.Context, tx *sql.Tx, id string, patch accountfeatures.Overrides) error {
	if patch.Dropbox != nil && !*patch.Dropbox {
		if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.dropbox_accounts WHERE user_id=$1`, id); err != nil {
			return err
		}
	}
	if patch.GitBridge != nil && !*patch.GitBridge {
		if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.git_access_tokens WHERE user_id=$1`, id); err != nil {
			return err
		}
	}
	for _, remote := range []struct {
		flag     *bool
		provider string
	}{
		{patch.GitHub, "github"},
		{patch.GitLab, "gitlab"},
		{patch.Gitea, "gitea"},
	} {
		if remote.flag != nil && !*remote.flag {
			if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.remote_git_credentials WHERE user_id=$1 AND provider=$2`, id, remote.provider); err != nil {
				return err
			}
		}
	}
	for _, ref := range []struct {
		flag     *bool
		provider string
	}{
		{patch.Zotero, "zotero"},
		{patch.Mendeley, "mendeley"},
	} {
		if ref.flag != nil && !*ref.flag {
			if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.reference_accounts WHERE user_id=$1 AND provider=$2`, id, ref.provider); err != nil {
				return err
			}
		}
	}
	return nil
}
