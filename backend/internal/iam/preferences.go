package iam

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

// PreferredSpellCheckLanguage returns the configured spell-check language for userID or 'en_US'.
func PreferredSpellCheckLanguage(ctx context.Context, q postgres.DBTX, userID string) (string, error) {
	var lang string
	err := q.QueryRowContext(ctx, `
		SELECT coalesce(
			(SELECT settings->>'spellCheckLanguage' FROM syntrofic_tex.user_preferences WHERE user_id=$1),
			'en_US'
		)`, userID).Scan(&lang)
	return lang, err
}

type PreferencesService struct {
	db *sql.DB
}

func NewPreferencesService(db *sql.DB) *PreferencesService {
	return &PreferencesService{db: db}
}

type settings map[string]json.RawMessage

type PreferencesState struct {
	Settings          settings
	Locale            string
	LearnedWords      []string
	InactiveTutorials []string
}

const defaultEditorSettings = `{
  "mode":"none","editorTheme":"textmate","editorLightTheme":"textmate","editorDarkTheme":"overleaf_dark",
  "overallTheme":"system","fontSize":12,"autoComplete":true,"autoPairDelimiters":true,"pdfViewer":"pdfjs",
  "syntaxValidation":true,"previewTabs":false,"fontFamily":"lucida","lineHeight":"normal","mathPreview":true,
  "breadcrumbs":false,"editorTabs":true,"nonBlinkingCursor":false,"referencesSearchMode":"advanced",
  "darkModePdf":false,"floatingMenu":true
}`

func DefaultPreferences() PreferencesState {
	var defaults settings
	// Static, valid JSON using the upstream editor metadata names.
	_ = json.Unmarshal([]byte(defaultEditorSettings), &defaults)
	return PreferencesState{Settings: defaults, LearnedWords: []string{}, InactiveTutorials: []string{}}
}

// InitialTheme is the value used by the original HTML theme bootstrap,
// before the browser loads the editor and project list.
func (s PreferencesState) InitialTheme() string {
	switch string(s.Settings["overallTheme"]) {
	case `""`:
		return "dark"
	case `"light-"`:
		return "light"
	default:
		return "system"
	}
}

func (s *PreferencesService) Load(ctx context.Context, user string) (PreferencesState, error) {
	state := DefaultPreferences()
	var persistedJSON, learnedWordsJSON, tutorialsJSON []byte
	err := s.db.QueryRowContext(ctx, `
		SELECT coalesce(p.settings,'{}'), coalesce(p.locale,''), coalesce(p.learned_words,'[]'),
		       coalesce((SELECT jsonb_agg(t.tutorial_key ORDER BY t.tutorial_key)
		  FROM syntrofic_tex.user_tutorials t WHERE t.user_id=$1 AND (t.completed OR t.postponed_until>now())), '[]')
		  FROM (SELECT $1::text AS user_id) current_user_id
		  LEFT JOIN syntrofic_tex.user_preferences p USING (user_id)`, user).
		Scan(&persistedJSON, &state.Locale, &learnedWordsJSON, &tutorialsJSON)
	if err != nil {
		return PreferencesState{}, err
	}
	var persisted settings
	if err := json.Unmarshal(persistedJSON, &persisted); err != nil {
		return PreferencesState{}, err
	}
	maps.Copy(state.Settings, persisted)
	if err := json.Unmarshal(learnedWordsJSON, &state.LearnedWords); err != nil {
		return PreferencesState{}, err
	}
	if err := json.Unmarshal(tutorialsJSON, &state.InactiveTutorials); err != nil {
		return PreferencesState{}, err
	}
	return state, nil
}

func (s *PreferencesService) write(ctx context.Context, user string, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.user_preferences (user_id)
		VALUES ($1) ON CONFLICT DO NOTHING`, user); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *PreferencesService) store(ctx context.Context, user string, patch settings, locale *string) error {
	return s.write(ctx, user, func(tx *sql.Tx) error {
		var previousJSON []byte
		if err := tx.QueryRowContext(ctx, `
			SELECT settings FROM syntrofic_tex.user_preferences
			WHERE user_id = $1 FOR UPDATE`, user).Scan(&previousJSON); err != nil {
			return err
		}
		var previous settings
		if err := json.Unmarshal(previousJSON, &previous); err != nil {
			return err
		}
		for name, value := range patch {
			if isReferenceProvider(name) {
				merged, err := mergeProvider(previous[name], value)
				if err != nil {
					return err
				}
				value = merged
			}
			previous[name] = value
		}
		encoded, err := json.Marshal(previous)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE syntrofic_tex.user_preferences SET settings = $2, locale = coalesce($3, locale)
			WHERE user_id = $1`, user, encoded, locale)
		return err
	})
}

func mergeProvider(previous, patch json.RawMessage) (json.RawMessage, error) {
	merged := settings{}
	if len(previous) > 0 {
		if err := json.Unmarshal(previous, &merged); err != nil {
			return nil, err
		}
	}
	var current settings
	if err := json.Unmarshal(patch, &current); err != nil {
		return nil, err
	}
	if merged == nil {
		merged = settings{}
	}
	maps.Copy(merged, current)
	return json.Marshal(merged)
}

const maxDictionarySize = 1 << 20

var errDictionaryLimit = errors.New("maximum dictionary size reached")

func (s *PreferencesService) storeWord(ctx context.Context, user, word string, learn bool) error {
	return s.write(ctx, user, func(tx *sql.Tx) error {
		var persisted []byte
		if err := tx.QueryRowContext(ctx, `
			SELECT learned_words FROM syntrofic_tex.user_preferences
			WHERE user_id = $1 FOR UPDATE`, user).Scan(&persisted); err != nil {
			return err
		}
		var words []string
		if err := json.Unmarshal(persisted, &words); err != nil {
			return err
		}
		index := slices.Index(words, word)
		switch {
		case learn && index < 0:
			words = append(words, word)
		case !learn && index >= 0:
			words = slices.Delete(words, index, index+1)
		default:
			return nil
		}
		encoded, err := json.Marshal(words)
		if err != nil {
			return err
		}
		if learn && len(encoded) > maxDictionarySize {
			return errDictionaryLimit
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE syntrofic_tex.user_preferences SET learned_words = $2 WHERE user_id = $1`, user, encoded)
		return err
	})
}
