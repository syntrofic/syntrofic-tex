package collaboration

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"unicode/utf16"

	"github.com/Deln0r/ygo"
)

type TextOperation struct {
	Position int     `json:"p"`
	Insert   *string `json:"i,omitempty"`
	Delete   *string `json:"d,omitempty"`
}

var ErrTextVersionChanged = errors.New("document version changed")

// ApplyTextOperations accepts the pinned editor's UTF-16 operations at
// the committed version. Both the legacy socket and Go/Wasm writes
// advance the same PostgreSQL document and project revision.
func (store *Store) ApplyTextOperations(ctx context.Context, name, userID string, version int64, operations []TextOperation) error {
	if version < 0 || len(operations) == 0 {
		return errUnusableUpdate
	}
	if err := store.Seed(ctx, name); err != nil {
		return err
	}
	return store.write(ctx, name, func(tx *sql.Tx, key documentKey) error {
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
		change := doc.WriteTxn()
		err = mutateText(change, content, operations)
		change.Commit()
		if err != nil {
			return err
		}
		_, err = saveMaterialized(ctx, tx, key, userID, content.String(), ygo.EncodeStateAsUpdate(doc))
		return err
	})
}

func mutateText(change *ygo.TransactionMut, text *ygo.Text, operations []TextOperation) error {
	for _, op := range operations {
		units := utf16.Encode([]rune(text.String()))
		if (op.Insert == nil) == (op.Delete == nil) || op.Position < 0 || op.Position > len(units) ||
			!characterBoundary(units, op.Position) {
			return errUnusableUpdate
		}
		if op.Insert != nil {
			if err := text.Insert(change, uint64(op.Position), *op.Insert); err != nil {
				return errUnusableUpdate
			}
			continue
		}
		removed := utf16.Encode([]rune(*op.Delete))
		end := op.Position + len(removed)
		if end > len(units) || !characterBoundary(units, end) || !slices.Equal(units[op.Position:end], removed) {
			return errUnusableUpdate
		}
		if err := text.Delete(change, uint64(op.Position), uint64(len(removed))); err != nil {
			return errUnusableUpdate
		}
	}
	return nil
}

func characterBoundary(units []uint16, index int) bool {
	return index == len(units) || units[index] < 0xDC00 || units[index] > 0xDFFF
}
