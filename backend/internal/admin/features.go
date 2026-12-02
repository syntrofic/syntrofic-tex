package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"

	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/texprofiles"
)

type userFeatures struct {
	accountfeatures.Effective
	Collaborators int `json:"collaborators"`
}

func (s *Service) userFeatures(ctx context.Context, q accountfeatures.Queryer, id string) (userFeatures, error) {
	timeout := texprofiles.DefaultTimeoutSeconds
	if s.config.Projects != nil {
		timeout = s.config.Projects.CompileProfiles().CompileTimeoutSeconds()
	}
	features, err := accountfeatures.ForUser(ctx, q, id, timeout)
	return userFeatures{Effective: features, Collaborators: -1}, err
}

func (s *Service) updateUserHTTP(w http.ResponseWriter, r *http.Request, actor auth.User) (any, error) {
	var body map[string]json.RawMessage
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	if err := decoder.Decode(&body); err != nil || decoder.Decode(new(any)) != io.EOF || len(body) == 0 {
		return nil, errBadRequest
	}
	var features accountfeatures.Overrides
	var ai *bool
	for key, raw := range body {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil || len(fields) == 0 {
			return nil, errBadRequest
		}
		switch key {
		case "features":
			patch, err := readFeatureUpdate(fields)
			if err != nil {
				return nil, err
			}
			features = patch
		case "aiFeatures":
			if len(fields) != 1 || json.Unmarshal(fields["enabled"], &ai) != nil || ai == nil {
				return nil, errBadRequest
			}
		default:
			return nil, errBadRequest
		}
	}
	return s.updateUserFeatures(r.Context(), actor, r.PathValue("userId"), features, ai)
}

func readFeatureUpdate(fields map[string]json.RawMessage) (accountfeatures.Overrides, error) {
	var features accountfeatures.Overrides
	for name, raw := range fields {
		var target any
		switch name {
		case "compileTimeout":
			target = &features.CompileTimeout
		case "versioning":
			target = &features.Versioning
		case "trackChanges":
			target = &features.TrackChanges
		default:
			return features, errBadRequest
		}
		if err := json.Unmarshal(raw, target); err != nil {
			return features, errBadRequest
		}
	}
	if features.Count() != len(fields) || features.CompileTimeout != nil &&
		(*features.CompileTimeout < 1 || *features.CompileTimeout > accountfeatures.MaxCompileTimeout) {
		return features, errBadRequest
	}
	return features, nil
}

func (s *Service) updateUserFeatures(ctx context.Context, actor auth.User, id string, patch accountfeatures.Overrides, ai *bool) (any, error) {
	changeFeatures := patch.Count() > 0
	if actor.ID == id {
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
		return nil
	})
	return result, err
}
