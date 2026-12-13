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
	err = store.writeWithCache(ctx, name, func(tx *sql.Tx, key documentKey) (*cachedDoc, error) {
		role, err := readEditorRole(ctx, tx, key, userID, true)
		if err != nil {
			return nil, err
		}
		meta, err := store.loadLockedDoc(ctx, tx, key)
		if err != nil {
			return nil, err
		}
		result.Version, result.Before = meta.version, meta.body
		if result.Version != version {
			return nil, ErrTextVersionChanged
		}
		refs, err := tracked.Load(ctx, tx, key.project, key.document)
		if err != nil {
			return nil, err
		}
		changes := tracked.Resolve(refs, meta.doc, meta.text)
		meta.doc.OnUpdate(func(update []byte, _ any) { result.Update = append([]byte(nil), update...) })
		change := meta.doc.WriteTxn()
		err = textops.Apply(change, meta.text, operations)
		change.Commit()
		if err != nil {
			return nil, err
		}
		if len(result.Update) == 0 {
			return nil, errUnusableUpdate
		}
		if err := updateTracked(ctx, tx, key, userID, role, EditorUpdateMode{}, meta.text, len(refs), changes, operations, &result); err != nil {
			return nil, err
		}
		result.After = meta.text.String()
		merged := ygo.EncodeStateAsUpdate(meta.doc)
		seq, rowCount, totalBytes, err := saveMaterializedWithMeta(ctx, tx, key, userID, result.After, meta, result.Update, merged, true)
		if err != nil {
			return nil, err
		}
		result.Sequence = seq
		result.Version++
		result.Changed = true
		return &cachedDoc{
			version:    result.Version,
			lastSeq:    seq,
			rowCount:   rowCount,
			totalBytes: totalBytes,
			state:      merged,
		}, nil
	})
	return result, err
}
