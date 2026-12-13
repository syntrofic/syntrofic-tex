package legacyimport

import (
	"context"
	"database/sql"
	"errors"

	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func (i *Importer) readFeatureOverrides(ctx context.Context, source string) (accountfeatures.Overrides, error) {
	id, _ := bson.ObjectIDFromHex(source)
	fields := []string{"featuresOverrides.note"}
	for _, key := range []string{
		"compileTimeout", "collaborators", "versioning", "trackChanges",
		"symbolPalette", "gitBridge", "dropbox", "github", "gitlab", "gitea", "zotero", "mendeley", "references",
	} {
		fields = append(fields, "features."+key, "featuresOverrides.features."+key)
	}
	var record bson.Raw
	err := i.source.Collection("users").FindOne(ctx, bson.M{"_id": id}, options.FindOne().SetProjection(projection(fields...))).Decode(&record)
	var value accountfeatures.Overrides
	if errors.Is(err, mongo.ErrNoDocuments) {
		return value, nil
	}
	if err != nil {
		return value, errors.New("read mapped account features")
	}
	current, _ := record.Lookup("features").DocumentOK()
	readFeatures(current, &value)
	// The pinned admin module applies its first admin-panel entry after the
	// effective user features and explicitly permits lowering them.
	if overrides, ok := record.Lookup("featuresOverrides").ArrayOK(); ok {
		items, _ := overrides.Values()
		for _, item := range items {
			override, ok := item.DocumentOK()
			if !ok {
				continue
			}
			if note, _ := override.Lookup("note").StringValueOK(); note == "admin-panel" {
				fields, _ := override.Lookup("features").DocumentOK()
				readFeatures(fields, &value)
				break
			}
		}
	}
	return value, nil
}

func readFeatures(record bson.Raw, target *accountfeatures.Overrides) {
	timeout := record.Lookup("compileTimeout")
	if seconds, ok := timeout.AsInt64OK(); ok && seconds >= 1 && seconds <= accountfeatures.MaxCompileTimeout {
		if raw, double := timeout.DoubleOK(); !double || raw == float64(seconds) {
			value := int(seconds)
			target.CompileTimeout = &value
		}
	}
	collaborators := record.Lookup("collaborators")
	if count, ok := collaborators.AsInt64OK(); ok && (count == -1 || (count >= 1 && count <= accountfeatures.MaxCollaborators)) {
		if raw, double := collaborators.DoubleOK(); !double || raw == float64(count) {
			value := int(count)
			target.Collaborators = &value
		}
	}
	for _, pair := range []struct {
		key string
		dst **bool
	}{
		{"versioning", &target.Versioning},
		{"trackChanges", &target.TrackChanges},
		{"symbolPalette", &target.SymbolPalette},
		{"gitBridge", &target.GitBridge},
		{"dropbox", &target.Dropbox},
		{"github", &target.GitHub},
		{"gitlab", &target.GitLab},
		{"gitea", &target.Gitea},
		{"zotero", &target.Zotero},
		{"mendeley", &target.Mendeley},
	} {
		if value, ok := record.Lookup(pair.key).BooleanOK(); ok {
			v := value
			*pair.dst = &v
		}
	}
}

func (i *Importer) importExistingAccountFeatures(ctx context.Context, tx *sql.Tx, result AccountResult, user string,
	features accountfeatures.Overrides, apply bool) (AccountResult, error) {
	if !apply {
		result.Status = "ready"
		return result, nil
	}
	claim, err := tx.ExecContext(ctx, `UPDATE syntrofic_tex.legacy_account_imports SET features_imported=true
		WHERE source=$1 AND source_user_id=$2 AND user_id=$3 AND NOT features_imported`, i.name, result.SourceUser, user)
	if err != nil {
		return result, targetError("claim account feature import", err)
	}
	updated, err := claim.RowsAffected()
	if err != nil {
		return result, targetError("claim account feature import", err)
	}
	if updated == 0 {
		result.Status = "already_imported"
		return result, nil
	}
	if err := accountfeatures.Import(ctx, tx, user, features); err != nil {
		return result, targetError("write account features", err)
	}
	if err := tx.Commit(); err != nil {
		return result, targetError("commit account features", err)
	}
	result.Status = "imported"
	return result, nil
}
