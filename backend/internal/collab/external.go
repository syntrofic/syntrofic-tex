package collab

import (
	"context"
	"database/sql"
	"time"

	"github.com/Deln0r/ygo"
	"github.com/syntrofic/syntrofic-tex/backend/internal/crdt"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

// ReplaceDocumentInTx applies an externally replaced document to its existing
// ygo state. The caller already holds the project lock and write permission.
func (store *Store) ReplaceDocumentInTx(ctx context.Context, tx *sql.Tx, projectID, documentID, author, after string) (projects.UploadedDocument, error) {
	return store.replaceDocumentInTx(ctx, tx, projectID, documentID, author, after, true, false)
}

// ReplaceGitDocumentInTx updates the collaboration state without advancing
// the project revision. The caller records one revision for the whole push.
func (store *Store) ReplaceGitDocumentInTx(ctx context.Context, tx *sql.Tx, projectID, documentID, author, after string) (projects.UploadedDocument, error) {
	return store.replaceDocumentInTx(ctx, tx, projectID, documentID, author, after, false, false)
}

// EditDocumentInTx applies an API edit using the same CRDT and review state as the editor.
func (store *Store) EditDocumentInTx(ctx context.Context, tx *sql.Tx, projectID, documentID, author, after string, track bool) (projects.UploadedDocument, error) {
	if !track {
		settings, err := ConfiguredTracking(ctx, tx, projectID)
		if err != nil {
			return projects.UploadedDocument{}, err
		}
		track = settings[author]
	}
	return store.replaceDocumentInTx(ctx, tx, projectID, documentID, author, after, true, track)
}

func (store *Store) replaceDocumentInTx(ctx context.Context, tx *sql.Tx, projectID, documentID, author, after string, advanceProject, track bool) (projects.UploadedDocument, error) {
	key := documentKey{project: projectID, document: documentID}
	store.evictCached(key)
	result := projects.UploadedDocument{ID: documentID, AuthorID: author, After: after}
	if err := projects.LockDocEntryForWriteTx(ctx, tx, projectID, documentID); err != nil {
		return result, err
	}
	var err error
	result.Version, result.Before, err = projects.ReadDocEntryMeta(ctx, tx, projectID, documentID)
	if err != nil {
		return result, err
	}
	if result.Before == after {
		return result, nil
	}
	updates, err := loadUpdates(ctx, tx, key)
	if err != nil {
		return result, err
	}
	state := ygo.NewDoc()
	for _, update := range updates {
		if err := ygo.ApplyUpdate(state, update); err != nil {
			return result, err
		}
	}
	text := ygo.NewText(state, "latex")
	if len(updates) == 0 && result.Before != "" {
		seed := state.WriteTxn()
		err := text.Insert(seed, 0, result.Before)
		seed.Commit()
		if err != nil {
			return result, err
		}
	}
	state.OnUpdate(func(update []byte, _ any) { result.Update = append([]byte(nil), update...) })
	refs, err := LoadTrackedRefs(ctx, tx, projectID, documentID)
	if err != nil {
		return result, err
	}
	changes := ResolveTrackedRefs(refs, state, text)
	operations := crdt.Replacement(result.Before, after)
	edit := state.WriteTxn()
	err = crdt.Apply(edit, text, operations)
	edit.Commit()
	if err != nil {
		return result, err
	}
	if len(result.Update) == 0 || text.String() != after {
		return result, errUnusableUpdate
	}
	if track || len(refs) > 0 {
		remaining := AdvanceTrackedChanges(changes, operations, author, time.Now(), track, false)
		if _, err := SaveTrackedChanges(ctx, tx, projectID, documentID, text, remaining); err != nil {
			return result, err
		}
	}
	merged := ygo.EncodeStateAsUpdate(state)
	if len(updates) == 0 {
		result.Update = merged
	}
	if _, err := writeMaterialized(ctx, tx, key, author, after, merged, advanceProject); err != nil {
		return result, err
	}
	result.Version++
	return result, nil
}
