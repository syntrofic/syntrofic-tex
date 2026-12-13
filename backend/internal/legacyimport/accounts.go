package legacyimport

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
	"github.com/syntrofic/syntrofic-tex/backend/internal/preferences"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Source fields are selected individually. The ace subdocument also contains
// unrelated third-party provider settings.
var editorFields = map[string]string{
	"mode": "mode", "theme": "editorTheme", "lightTheme": "editorLightTheme", "darkTheme": "editorDarkTheme",
	"overallTheme": "overallTheme", "fontSize": "fontSize", "autoComplete": "autoComplete",
	"autoPairDelimiters": "autoPairDelimiters", "spellCheckLanguage": "spellCheckLanguage", "pdfViewer": "pdfViewer",
	"syntaxValidation": "syntaxValidation", "previewTabs": "previewTabs", "fontFamily": "fontFamily", "lineHeight": "lineHeight",
	"mathPreview": "mathPreview", "breadcrumbs": "breadcrumbs", "editorTabs": "editorTabs", "nonBlinkingCursor": "nonBlinkingCursor",
	"referencesSearchMode": "referencesSearchMode", "darkModePdf": "darkModePdf", "floatingMenu": "floatingMenu",
}

type AccountResult struct {
	SourceUser string `json:"source_user"`
	Status     string `json:"status"`
	Settings   int    `json:"editor_settings"`
	Words      int    `json:"learned_words"`
	Tutorials  int    `json:"tutorials"`
	Tags       int    `json:"personal_tags"`
	Features   int    `json:"feature_overrides,omitempty"`
	Error      string `json:"error,omitempty"`
}

type accountSettings struct {
	editor    map[string]json.RawMessage
	words     []string
	tutorials map[string]*time.Time // nil date means completed.
	tags      []sourceTag
}

func (i *Importer) Accounts() []string { return sortedKeys(i.users) }

func (i *Importer) RunAccount(ctx context.Context, source string, apply bool) (AccountResult, error) {
	result := AccountResult{SourceUser: source}
	user := i.users[source]
	if user == "" {
		return result, errors.New("account import requires an explicit mapping")
	}
	tx, err := i.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: !apply})
	if err != nil {
		return result, targetError("begin account settings import", err)
	}
	defer tx.Rollback()
	if err := i.checkUsers(ctx, tx, map[string]string{source: user}, apply); err != nil {
		return result, err
	}
	already, featuresImported, err := i.importedAccount(ctx, tx, source, user)
	if err != nil || featuresImported {
		result.Status = "already_imported"
		return result, err
	}
	features, err := i.readFeatureOverrides(ctx, source)
	if err != nil {
		return result, err
	}
	result.Features = features.Count()
	if already {
		return i.importExistingAccountFeatures(ctx, tx, result, user, features, apply)
	}
	account, err := i.readAccount(ctx, source)
	if err != nil {
		return result, err
	}
	result.Settings, result.Words = len(account.editor), len(account.words)
	result.Tutorials, result.Tags = len(account.tutorials), len(account.tags)
	if !apply {
		for _, tag := range account.tags {
			if err := writeTag(ctx, tx, tag, user, "", true); err != nil {
				return result, targetError("check personal tags", err)
			}
		}
		result.Status = "ready"
		return result, nil
	}
	insert, err := tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.legacy_account_imports (source,source_user_id,user_id,features_imported)
		VALUES ($1,$2,$3,true) ON CONFLICT DO NOTHING`, i.name, source, user)
	if err != nil {
		return result, targetError("record account settings import", err)
	}
	created, err := insert.RowsAffected()
	if err != nil {
		return result, targetError("record account settings import", err)
	}
	if created == 0 {
		_, _, err := i.importedAccount(ctx, tx, source, user)
		result.Status = "already_imported"
		return result, err
	}
	if err := account.write(ctx, tx, user); err != nil {
		return result, targetError("write account settings", err)
	}
	if err := accountfeatures.Import(ctx, tx, user, features); err != nil {
		return result, targetError("write account features", err)
	}
	if err := tx.Commit(); err != nil {
		return result, targetError("commit account settings", err)
	}
	result.Status = "imported"
	return result, nil
}

func (i *Importer) importedAccount(ctx context.Context, tx *sql.Tx, source, user string) (bool, bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT source_user_id,user_id,features_imported FROM syntrofic_tex.legacy_account_imports
		WHERE source=$1 AND (source_user_id=$2 OR user_id=$3)`, i.name, source, user)
	if err != nil {
		return false, false, targetError("check account settings provenance", err)
	}
	defer rows.Close()
	if !rows.Next() {
		return false, false, rows.Err()
	}
	var original, target string
	var featuresImported bool
	if err := rows.Scan(&original, &target, &featuresImported); err != nil {
		return false, false, err
	}
	if original != source || target != user {
		return false, false, errors.New("account settings were already imported with a different mapping")
	}
	return true, featuresImported, nil
}

func (i *Importer) readAccount(ctx context.Context, source string) (accountSettings, error) {
	account := accountSettings{editor: map[string]json.RawMessage{}, words: []string{}, tutorials: map[string]*time.Time{}}
	id, _ := bson.ObjectIDFromHex(source)
	keys := preferences.TutorialKeys()
	fields := []string{"_id"}
	for _, field := range sortedKeys(editorFields) {
		fields = append(fields, "ace."+field)
	}
	for _, key := range keys {
		fields = append(fields, "completedTutorials."+key)
	}
	var raw bson.Raw
	err := i.source.Collection("users").FindOne(ctx, bson.M{"_id": id}, options.FindOne().SetProjection(projection(fields...))).Decode(&raw)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return account, errors.New("read mapped editor and tutorial settings")
	}
	for sourceName, targetName := range editorFields {
		value := jsonEditorSetting(raw.Lookup("ace", sourceName))
		if value != nil && preferences.ValidSetting(targetName, value) {
			account.editor[targetName] = value
		}
	}
	for _, key := range keys {
		if until, valid := tutorialState(raw.Lookup("completedTutorials", key)); valid {
			account.tutorials[key] = until
		}
	}
	// Despite the field name, the pinned spelling controller supplies the
	// authenticated user's ID here. Project only learned words.
	dictionaries, err := query[struct {
		Words []string `bson:"learnedWords"`
	}](ctx, i.source, "spellingPreferences", bson.M{"token": bson.M{"$in": []any{source, id}}}, "learnedWords")
	if err != nil {
		return account, err
	}
	seen := map[string]bool{}
	for _, dictionary := range dictionaries {
		for _, word := range dictionary.Words {
			if word != "" && !strings.ContainsRune(word, 0) && !seen[word] {
				account.words = append(account.words, word)
				seen[word] = true
			}
		}
	}
	account.tags, err = i.readSourceTags(ctx, bson.M{"user_id": source})
	return account, err
}

func jsonEditorSetting(raw bson.RawValue) json.RawMessage {
	var value any
	switch raw.Type {
	case bson.TypeString:
		value, _ = raw.StringValueOK()
	case bson.TypeBoolean:
		value, _ = raw.BooleanOK()
	case bson.TypeInt32, bson.TypeInt64:
		value, _ = raw.AsInt64OK()
	case bson.TypeDouble:
		value, _ = raw.DoubleOK()
	default:
		return nil
	}
	data, _ := json.Marshal(value)
	return data
}

func tutorialState(raw bson.RawValue) (*time.Time, bool) {
	if _, legacy := raw.DateTimeOK(); legacy {
		return nil, true
	}
	record, ok := raw.DocumentOK()
	if !ok {
		return nil, false
	}
	state, _ := record.Lookup("state").StringValueOK()
	switch state {
	case "completed":
		return nil, true
	case "postponed":
		until, ok := record.Lookup("postponedUntil").TimeOK()
		if !ok {
			updated, valid := record.Lookup("updatedAt").TimeOK()
			if !valid {
				return nil, false
			}
			until = updated.Add(24 * time.Hour)
		}
		return &until, true
	default:
		return nil, false
	}
}

func (account accountSettings) write(ctx context.Context, tx *sql.Tx, user string) error {
	if len(account.editor) != 0 || len(account.words) != 0 {
		settings, err := json.Marshal(account.editor)
		if err != nil {
			return err
		}
		words, err := json.Marshal(account.words)
		if err != nil {
			return err
		}
		// Current editor values, dictionary, and locale are authoritative.
		_, err = tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.user_preferences AS p (user_id,settings,learned_words)
			VALUES ($1,$2::jsonb,$3::jsonb)
			ON CONFLICT (user_id) DO UPDATE SET
			    settings = EXCLUDED.settings || p.settings,
			    learned_words = CASE WHEN p.learned_words = '[]'::jsonb THEN EXCLUDED.learned_words ELSE p.learned_words END`, user, settings, words)
		if err != nil {
			return err
		}
	}
	for key, until := range account.tutorials {
		if _, err := tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.user_tutorials (user_id,tutorial_key,completed,postponed_until)
			VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING`, user, key, until == nil, until); err != nil {
			return err
		}
	}
	for _, tag := range account.tags {
		if err := writeTag(ctx, tx, tag, user, "", false); err != nil {
			return err
		}
	}
	return nil
}
