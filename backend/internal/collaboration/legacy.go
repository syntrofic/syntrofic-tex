package collaboration

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Deln0r/ygo"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/textops"
)

var ErrTextVersionChanged = errors.New("document version changed")

// ApplyTextOperations accepts the pinned editor's UTF-16 operations at
// the committed version. Both the legacy socket and Go/Wasm writes
// advance the same PostgreSQL document and project revision.
func (store *Store) ApplyTextOperations(ctx context.Context, name, userID string, version int64, operations []textops.Operation) ([]byte, error) {
	if version < 0 || len(operations) == 0 {
		return nil, errUnusableUpdate
	}
	if err := store.Seed(ctx, name); err != nil {
		return nil, err
	}
	var delta []byte
	err := store.write(ctx, name, func(tx *sql.Tx, key documentKey) error {
		if err := lockEditor(ctx, tx, key, userID); err != nil {
			return err
		}
		var current int64
		if err := tx.QueryRowContext(ctx, `
			SELECT version FROM syntrofic_tex.project_entries
			WHERE project_id = $1 AND id = $2`, key.project, key.document).Scan(&current); err != nil {
			return err
		}
		if current != version {
			return ErrTextVersionChanged
		}

		updates, err := loadUpdates(ctx, tx, key)
		if err != nil {
			return err
		}
		doc := ygo.NewDoc()
		for _, update := range updates {
			if err := ygo.ApplyUpdate(doc, update); err != nil {
				return err
			}
		}
		content := ygo.NewText(doc, "latex")
		doc.OnUpdate(func(update []byte, _ any) { delta = append([]byte(nil), update...) })
		change := doc.WriteTxn()
		err = textops.Apply(change, content, operations)
		change.Commit()
		if err != nil {
			return err
		}
		_, err = saveMaterialized(ctx, tx, key, userID, content.String(), ygo.EncodeStateAsUpdate(doc))
		return err
	})
	return delta, err
}
