package collaboration

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Deln0r/ygo"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/textops"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/tracked"
)

var ErrTextVersionChanged = errors.New("document version changed")

// ApplyTextOperations accepts the pinned editor's UTF-16 operations at
// the committed version. Both the legacy socket and Go/Wasm writes
// advance the same PostgreSQL document and project revision.
func (store *Store) ApplyTextOperations(ctx context.Context, name, userID string, version int64, operations []textops.Operation) ([]byte, error) {
	result, err := store.CommitTextOperations(ctx, name, userID, version, operations)
	return result.Update, err
}

func (store *Store) CommitTextOperations(ctx context.Context, name, userID string, version int64, operations []textops.Operation) (result CommitResult, err error) {
	if version < 0 || len(operations) == 0 {
		return result, errUnusableUpdate
	}
	if err := store.Seed(ctx, name); err != nil {
		return result, err
	}
	err = store.write(ctx, name, func(tx *sql.Tx, key documentKey) error {
		role, err := readEditorRole(ctx, tx, key, userID, true)
		if err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `
			SELECT version, body FROM syntrofic_tex.project_entries
			WHERE project_id = $1 AND id = $2`, key.project, key.document).Scan(&result.Version, &result.Before); err != nil {
			return err
		}
		if result.Version != version {
			return ErrTextVersionChanged
		}

		updates, err := loadUpdates(ctx, tx, key)
		if err != nil {
			return err
		}
		doc, content, err := loadDocumentState(updates)
		if err != nil {
			return err
		}
		refs, err := tracked.Load(ctx, tx, key.project, key.document)
		if err != nil {
			return err
		}
		changes := tracked.Resolve(refs, doc, content)
		doc.OnUpdate(func(update []byte, _ any) { result.Update = append([]byte(nil), update...) })
		change := doc.WriteTxn()
		err = textops.Apply(change, content, operations)
		change.Commit()
		if err != nil {
			return err
		}
		if len(result.Update) == 0 {
			return errUnusableUpdate
		}
		if err := updateTracked(ctx, tx, key, userID, role, EditorUpdateMode{}, content, len(refs), changes, operations, &result); err != nil {
			return err
		}
		result.After = content.String()
		result.Sequence, err = saveMaterialized(ctx, tx, key, userID, result.After, ygo.EncodeStateAsUpdate(doc))
		result.Version++
		result.Changed = err == nil
		return err
	})
	return result, err
}
