package collaboration

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/persist"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/textops"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/tracked"
)

var errDocumentName = errors.New("invalid collaboration document name")

type documentKey struct {
	project, document string
}

// Name uses two opaque upstream-compatible IDs and scopes each document
// to its owning project for routing, authorization and database lookup.
func Name(projectID, documentID string) string {
	return projectID + "/" + documentID
}

func parseName(name string) (documentKey, error) {
	project, document, ok := strings.Cut(name, "/")
	if !ok || !validID(project) || !validID(document) {
		return documentKey{}, errDocumentName
	}
	return documentKey{project: project, document: document}, nil
}

func validID(id string) bool {
	if len(id) != 24 || strings.ToLower(id) != id {
		return false
	}
	var decoded [12]byte
	_, err := hex.Decode(decoded[:], []byte(id))
	return err == nil
}

// Store persists the binary ygo update log in PostgreSQL and caches recently
// active document states in memory.
type Store struct {
	db        *sql.DB
	cacheOnce sync.Once
	docs      *docCache
}

var _ persist.Store = (*Store)(nil)

func NewStore(db *sql.DB) *Store {
	return &Store{db: db, docs: newDocCache()}
}

// Seed stores the initial editor contents exactly once, before any client
// receives or writes an update. The seed survives application restarts
// with the same item identifiers.
func (store *Store) Seed(ctx context.Context, name string) error {
	return store.write(ctx, name, func(tx *sql.Tx, key documentKey) error {
		return seedDocument(ctx, tx, key)
	})
}

// SeedInTx initializes a document for a caller that has already locked and
// authorized the containing project in the same transaction.
func (store *Store) SeedInTx(ctx context.Context, tx *sql.Tx, name string) error {
	key, err := parseName(name)
	if err != nil {
		return err
	}
	store.evictCached(key)
	return seedDocument(ctx, tx, key)
}

func seedDocument(ctx context.Context, tx *sql.Tx, key documentKey) error {
	exists, err := documentExists(ctx, tx, key)
	if err != nil || exists {
		return err
	}
	var content string
	if err := tx.QueryRowContext(ctx, `SELECT body FROM syntrofic_tex.project_entries
		WHERE project_id = $1 AND id = $2 AND kind='doc'`, key.project, key.document).Scan(&content); err != nil {
		return err
	}
	doc := ygo.NewDoc()
	text := ygo.NewText(doc, "latex")
	change := doc.WriteTxn()
	err = text.Insert(change, 0, content)
	change.Commit()
	if err != nil {
		return err
	}
	return insertUpdate(ctx, tx, key, ygo.EncodeStateAsUpdate(doc))
}

var errCannotEdit = errors.New("user cannot edit document")
var errUnusableUpdate = errors.New("document update does not apply to the persisted state")

// Commit validates the update against the committed document, then
// stores it before the caller acknowledges the edit. The membership
// check holds a share lock so a role change can't race the write.
func (store *Store) Commit(ctx context.Context, name, userID string, update []byte) (sequence int64, err error) {
	result, err := store.CommitUpdate(ctx, name, userID, update)
	return result.Sequence, err
}

type CommitResult struct {
	Sequence       int64
	Version        int64
	Before         string
	After          string
	Changed        bool
	Update         []byte
	Tracked        []tracked.Ref
	TrackedChanged bool
}

// CommitUpdate returns the version assigned in the same transaction as the
// CRDT state and materialized project. It describes what legacy peers need
// to render for the same committed edit.
func (store *Store) CommitUpdate(ctx context.Context, name, userID string, update []byte) (result CommitResult, err error) {
	return store.CommitEditorUpdate(ctx, name, userID, update, EditorUpdateMode{})
}

type EditorUpdateMode struct {
	Undo  bool `json:"undo"`
	Track bool `json:"track"`
}

// CommitEditorUpdate also commits tracked ranges. The authenticated role and
// project's current settings determine whether to track an incoming edit.
func (store *Store) CommitEditorUpdate(ctx context.Context, name, userID string, update []byte, mode EditorUpdateMode) (result CommitResult, err error) {
	if len(update) == 0 || len(update) > maxMergedStateBytes {
		return result, errUnusableUpdate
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
		before := meta.text.String()
		ranges, err := tracked.Load(ctx, tx, key.project, key.document)
		if err != nil {
			return nil, err
		}
		changes := tracked.Resolve(ranges, meta.doc, meta.text)
		var delta []ygo.DeltaOp
		var invalidCRDT bool
		meta.doc.OnAfterTransaction(func(mut *ygo.TransactionMut) {
			if len(mut.SubdocsAdded()) > 0 || len(mut.SubdocsRemoved()) > 0 || len(mut.SubdocsLoaded()) > 0 {
				invalidCRDT = true
				return
			}
			for _, br := range mut.ChangedTypes() {
				if br != meta.text.Branch() || len(mut.ChangedKeys(br)) > 0 {
					invalidCRDT = true
					return
				}
			}
		})
		meta.text.Observe(func(event *ygo.TextEvent) { delta = event.Delta })
		if err := ygo.ApplyUpdate(meta.doc, update); err != nil || ygo.HasPending(meta.doc) || invalidCRDT || len(meta.doc.Subdocs()) > 0 || meta.text.Branch().HasFormatting {
			return nil, errUnusableUpdate
		}
		for _, op := range delta {
			if op.Embed != nil || len(op.Attributes) > 0 {
				return nil, errUnusableUpdate
			}
		}
		result.After = meta.text.String()
		if uint64(len(utf16.Encode([]rune(result.After)))) != meta.text.Length() {
			return nil, errUnusableUpdate
		}
		merged := ygo.EncodeStateAsUpdate(meta.doc)
		if len(merged) > maxMergedStateBytes {
			return nil, errUnusableUpdate
		}
		if len(delta) == 0 && meta.rowCount > 0 && bytes.Equal(meta.priorMerged, merged) {
			result.Sequence = meta.lastSeq
			return &cachedDoc{
				version:    meta.version,
				lastSeq:    meta.lastSeq,
				rowCount:   meta.rowCount,
				totalBytes: meta.totalBytes,
				state:      merged,
			}, nil
		}
		operations := textops.FromDelta(utf16.Encode([]rune(before)), delta)
		if err := updateTracked(ctx, tx, key, userID, role, mode, meta.text, len(ranges), changes, operations, &result); err != nil {
			return nil, err
		}
		if result.After == result.Before && !result.TrackedChanged {
			if len(result.After) > maxLiveDocBytes || strings.ContainsRune(result.After, 0) {
				return nil, errUnusableUpdate
			}
			seq, rowCount, totalBytes, err := persistUpdatesTx(ctx, tx, key, meta, update, merged)
			if err != nil {
				return nil, err
			}
			result.Sequence = seq
			result.Update = update
			return &cachedDoc{
				version:    result.Version,
				lastSeq:    seq,
				rowCount:   rowCount,
				totalBytes: totalBytes,
				state:      merged,
			}, nil
		}
		seq, rowCount, totalBytes, err := saveMaterializedWithMeta(ctx, tx, key, userID, result.After, meta, update, merged, true)
		if err != nil {
			return nil, err
		}
		result.Sequence = seq
		result.Version++
		result.Changed = true
		result.Update = update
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

// ReadState reads the document version and its update bytes from one
// PostgreSQL snapshot, serving merged hot documents from cache when the
// persisted version and sequence match.
func (store *Store) ReadState(ctx context.Context, name string) (int64, []byte, error) {
	key, err := parseName(name)
	if err != nil {
		return 0, nil, err
	}
	tx, err := store.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback()
	var version, maxSeq int64
	var count int
	err = tx.QueryRowContext(ctx, `
		SELECT e.version, coalesce(max(u.sequence), 0), count(u.sequence)
		  FROM syntrofic_tex.project_entries e
		  LEFT JOIN syntrofic_tex.document_updates u
		    ON u.project_id = e.project_id AND u.document_id = e.id
		 WHERE e.project_id = $1 AND e.id = $2
		 GROUP BY e.version`, key.project, key.document).Scan(&version, &maxSeq, &count)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && count == 0) {
		return 0, nil, persist.ErrUnknownDocument
	}
	if err != nil {
		return 0, nil, err
	}
	if cached, ok := store.getCached(key); ok && cached.version == version && cached.lastSeq == maxSeq && cached.rowCount == count {
		return version, cached.state, nil
	}
	updates, err := loadUpdates(ctx, tx, key)
	if err != nil {
		return 0, nil, err
	}
	if len(updates) == 0 {
		return 0, nil, persist.ErrUnknownDocument
	}
	state, err := persist.MergeUpdates(updates)
	return version, state, err
}

func lockEditor(ctx context.Context, tx *sql.Tx, key documentKey, userID string) error {
	_, err := readEditorRole(ctx, tx, key, userID, false)
	return err
}

func readEditorRole(ctx context.Context, tx *sql.Tx, key documentKey, userID string, allowReview bool) (string, error) {
	var role string
	err := tx.QueryRowContext(ctx, `
		SELECT role FROM syntrofic_tex.project_members
		WHERE project_id = $1 AND user_id = $2
		AND syntrofic_tex.project_membership_active(project_id,user_id) FOR SHARE`, key.project, userID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && role != "owner" && role != "readAndWrite" && (!allowReview || role != "review")) {
		return "", errCannotEdit
	}
	if err != nil {
		return "", err
	}
	return role, nil
}

func loadDocumentState(updates [][]byte) (*ygo.Doc, *ygo.Text, error) {
	doc := ygo.NewDoc()
	for _, update := range updates {
		if err := ygo.ApplyUpdate(doc, update); err != nil {
			return nil, nil, err
		}
	}
	return doc, ygo.NewText(doc, "latex"), nil
}

func updateTracked(ctx context.Context, tx *sql.Tx, key documentKey, userID, role string, mode EditorUpdateMode,
	text *ygo.Text, priorCount int, changes []tracked.Change, ops []textops.Operation, result *CommitResult,
) error {
	if len(ops) == 0 {
		return nil
	}
	enabled, author, err := tracked.Mode(ctx, tx, key.project, userID, role)
	if err != nil {
		return err
	}
	enabled = enabled || mode.Track
	if priorCount == 0 && !enabled {
		return nil
	}
	changes = tracked.Advance(changes, ops, author, time.Now(), enabled, mode.Undo)
	result.Tracked, err = tracked.Save(ctx, tx, key.project, key.document, text, changes)
	result.TrackedChanged = err == nil
	return err
}

func saveMaterialized(ctx context.Context, tx *sql.Tx, key documentKey, userID, content string, merged []byte) (int64, error) {
	return writeMaterialized(ctx, tx, key, userID, content, merged, true)
}

const (
	maxLiveDocBytes     = 2 << 20
	maxMergedStateBytes = 8 << 20
	maxIncrementalRows  = 32
	maxIncrementalBytes = 64 << 10
)

type lockedDocState struct {
	version     int64
	body        string
	lastSeq     int64
	rowCount    int
	totalBytes  int
	priorMerged []byte
	doc         *ygo.Doc
	text        *ygo.Text
}

func (store *Store) loadLockedDoc(ctx context.Context, tx *sql.Tx, key documentKey) (lockedDocState, error) {
	var state lockedDocState
	if err := tx.QueryRowContext(ctx, `
		SELECT e.version, coalesce(e.body, ''),
		       coalesce(max(u.sequence), 0),
		       count(u.sequence),
		       coalesce(sum(octet_length(u.payload)), 0)
		  FROM syntrofic_tex.project_entries e
		  LEFT JOIN syntrofic_tex.document_updates u
		    ON u.project_id = e.project_id AND u.document_id = e.id
		 WHERE e.project_id = $1 AND e.id = $2
		 GROUP BY e.version, e.body`,
		key.project, key.document).Scan(&state.version, &state.body, &state.lastSeq, &state.rowCount, &state.totalBytes); err != nil {
		return lockedDocState{}, err
	}
	if state.rowCount > 0 {
		if cached, ok := store.getCached(key); ok &&
			cached.version == state.version &&
			cached.lastSeq == state.lastSeq &&
			cached.rowCount == state.rowCount {
			doc := ygo.NewDoc()
			if err := ygo.ApplyUpdate(doc, cached.state); err == nil {
				state.doc = doc
				state.text = ygo.NewText(doc, "latex")
				state.priorMerged = cached.state
				return state, nil
			}
			store.evictCached(key)
		}
	}
	updates, err := loadUpdates(ctx, tx, key)
	if err != nil {
		return lockedDocState{}, err
	}
	doc, text, err := loadDocumentState(updates)
	if err != nil {
		return lockedDocState{}, errUnusableUpdate
	}
	state.doc = doc
	state.text = text
	if len(updates) == 1 {
		state.priorMerged = updates[0]
	} else if len(updates) > 1 {
		state.priorMerged = ygo.EncodeStateAsUpdate(doc)
	}
	return state, nil
}

func setChangedEntryID(ctx context.Context, tx *sql.Tx, entryID string) error {
	_, err := tx.ExecContext(ctx, `SELECT set_config('syntrofic_tex.changed_entry_id', $1, true)`, entryID)
	return err
}

func persistUpdatesTx(ctx context.Context, tx *sql.Tx, key documentKey, meta lockedDocState, deltaUpdate, merged []byte) (int64, int, int, error) {
	if meta.rowCount > 0 && len(deltaUpdate) > 0 &&
		meta.rowCount+1 < maxIncrementalRows && meta.totalBytes+len(deltaUpdate) < maxIncrementalBytes {
		var seq int64
		err := tx.QueryRowContext(ctx, `
			INSERT INTO syntrofic_tex.document_updates (project_id, document_id, payload)
			VALUES ($1, $2, $3) RETURNING sequence`, key.project, key.document, deltaUpdate).Scan(&seq)
		return seq, meta.rowCount + 1, meta.totalBytes + len(deltaUpdate), err
	}
	if err := deleteUpdates(ctx, tx, key); err != nil {
		return 0, 0, 0, err
	}
	var seq int64
	err := tx.QueryRowContext(ctx, `
		INSERT INTO syntrofic_tex.document_updates (project_id, document_id, payload)
		VALUES ($1, $2, $3) RETURNING sequence`, key.project, key.document, merged).Scan(&seq)
	return seq, 1, len(merged), err
}

func saveMaterializedWithMeta(ctx context.Context, tx *sql.Tx, key documentKey, userID, content string,
	meta lockedDocState, deltaUpdate, merged []byte, singleEntryHistory bool,
) (int64, int, int, error) {
	if len(merged) > maxMergedStateBytes || len(content) > maxLiveDocBytes || strings.ContainsRune(content, 0) {
		return 0, 0, 0, errUnusableUpdate
	}
	if singleEntryHistory {
		if err := setChangedEntryID(ctx, tx, key.document); err != nil {
			return 0, 0, 0, err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE syntrofic_tex.project_entries SET body = $3, version = version + 1
		WHERE project_id = $1 AND id = $2`, key.project, key.document, content); err != nil {
		return 0, 0, 0, err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE syntrofic_tex.projects
		SET revision = revision + 1, last_updated = CURRENT_TIMESTAMP, last_updated_by = $2
		WHERE id = $1`, key.project, userID); err != nil {
		return 0, 0, 0, err
	}
	return persistUpdatesTx(ctx, tx, key, meta, deltaUpdate, merged)
}

func writeMaterialized(ctx context.Context, tx *sql.Tx, key documentKey, userID, content string, merged []byte, advanceProject bool) (int64, error) {
	if len(merged) > maxMergedStateBytes || len(content) > maxLiveDocBytes || strings.ContainsRune(content, 0) {
		return 0, errUnusableUpdate
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE syntrofic_tex.project_entries SET body = $3, version = version + 1
		WHERE project_id = $1 AND id = $2`, key.project, key.document, content); err != nil {
		return 0, err
	}
	if advanceProject {
		if _, err := tx.ExecContext(ctx, `
			UPDATE syntrofic_tex.projects
			SET revision = revision + 1, last_updated = CURRENT_TIMESTAMP, last_updated_by = $2
			WHERE id = $1`, key.project, userID); err != nil {
			return 0, err
		}
	}
	if err := deleteUpdates(ctx, tx, key); err != nil {
		return 0, err
	}
	var sequence int64
	err := tx.QueryRowContext(ctx, `
		INSERT INTO syntrofic_tex.document_updates (project_id, document_id, payload)
		VALUES ($1, $2, $3) RETURNING sequence`, key.project, key.document, merged).Scan(&sequence)
	return sequence, err
}

func (store *Store) StoreUpdate(ctx context.Context, name string, update []byte) error {
	if len(update) == 0 {
		return persist.ErrEmptyUpdate
	}
	if len(update) > maxMergedStateBytes {
		return errUnusableUpdate
	}
	return store.write(ctx, name, func(tx *sql.Tx, key documentKey) error {
		return insertUpdate(ctx, tx, key, update)
	})
}

func (store *Store) GetUpdates(ctx context.Context, name string) ([][]byte, error) {
	key, err := parseName(name)
	if err != nil {
		return nil, err
	}
	return loadUpdates(ctx, store.db, key)
}

func (store *Store) Flush(ctx context.Context, name string) error {
	err := store.write(ctx, name, func(tx *sql.Tx, key documentKey) error {
		updates, err := loadUpdates(ctx, tx, key)
		if err != nil || len(updates) < 2 {
			return err
		}
		merged, err := persist.MergeUpdates(updates)
		if err != nil {
			return err
		}
		if len(merged) > maxMergedStateBytes {
			return errUnusableUpdate
		}
		if err := deleteUpdates(ctx, tx, key); err != nil {
			return err
		}
		return insertUpdate(ctx, tx, key, merged)
	})
	if errors.Is(err, persist.ErrUnknownDocument) {
		return nil
	}
	return err
}

func (store *Store) DocumentExists(ctx context.Context, name string) (bool, error) {
	key, err := parseName(name)
	if err != nil {
		return false, err
	}
	return documentExists(ctx, store.db, key)
}

func (store *Store) ListDocuments(ctx context.Context) ([]string, error) {
	rows, err := store.db.QueryContext(ctx, `
		SELECT DISTINCT project_id, document_id
		FROM syntrofic_tex.document_updates ORDER BY project_id, document_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var key documentKey
		if err := rows.Scan(&key.project, &key.document); err != nil {
			return nil, err
		}
		names = append(names, Name(key.project, key.document))
	}
	return names, rows.Err()
}

func (store *Store) ClearDocument(ctx context.Context, name string) error {
	err := store.write(ctx, name, func(tx *sql.Tx, key documentKey) error {
		var hasReviewRefs bool
		if err := tx.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM syntrofic_tex.review_threads WHERE project_id = $1 AND document_id = $2
			) OR EXISTS (
				SELECT 1 FROM syntrofic_tex.review_changes WHERE project_id = $1 AND document_id = $2
			)`, key.project, key.document).Scan(&hasReviewRefs); err != nil {
			return err
		}
		if hasReviewRefs {
			updates, err := loadUpdates(ctx, tx, key)
			if err != nil {
				return err
			}
			if len(updates) > 0 {
				merged, err := persist.MergeUpdates(updates)
				if err != nil {
					return err
				}
				if err := deleteUpdates(ctx, tx, key); err != nil {
					return err
				}
				return insertUpdate(ctx, tx, key, merged)
			}
			if err := deleteUpdates(ctx, tx, key); err != nil {
				return err
			}
			return seedDocument(ctx, tx, key)
		}
		return deleteUpdates(ctx, tx, key)
	})
	if errors.Is(err, persist.ErrUnknownDocument) {
		return nil
	}
	return err
}

func (store *Store) Close() error {
	return nil
}

func (store *Store) write(ctx context.Context, name string, change func(*sql.Tx, documentKey) error) error {
	return store.writeWithCache(ctx, name, func(tx *sql.Tx, key documentKey) (*cachedDoc, error) {
		return nil, change(tx, key)
	})
}

func (store *Store) writeWithCache(ctx context.Context, name string, change func(*sql.Tx, documentKey) (*cachedDoc, error)) error {
	key, err := parseName(name)
	if err != nil {
		return err
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		store.evictCached(key)
		return err
	}
	defer tx.Rollback()

	// Project mutations take the project lock before the document lock.
	// Use the same order when writes update the materialized project state.
	var lockID string
	err = tx.QueryRowContext(ctx, `
		SELECT id FROM syntrofic_tex.projects WHERE id = $1 FOR UPDATE`, key.project).Scan(&lockID)
	if errors.Is(err, sql.ErrNoRows) {
		store.evictCached(key)
		return persist.ErrUnknownDocument
	}
	if err != nil {
		store.evictCached(key)
		return err
	}
	var kind string
	err = tx.QueryRowContext(ctx, `
		SELECT kind FROM syntrofic_tex.project_entries
		WHERE project_id = $1 AND id = $2 FOR UPDATE`, key.project, key.document).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && kind != "doc") {
		store.evictCached(key)
		return persist.ErrUnknownDocument
	}
	if err != nil {
		store.evictCached(key)
		return err
	}
	nextCache, err := change(tx, key)
	if err != nil {
		store.evictCached(key)
		return err
	}
	if err := tx.Commit(); err != nil {
		store.evictCached(key)
		return err
	}
	if nextCache != nil {
		store.putCached(key, *nextCache)
	} else {
		store.evictCached(key)
	}
	return nil
}

type updateQueries interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func loadUpdates(ctx context.Context, query updateQueries, key documentKey) ([][]byte, error) {
	rows, err := query.QueryContext(ctx, `
		SELECT payload FROM syntrofic_tex.document_updates
		WHERE project_id = $1 AND document_id = $2 ORDER BY sequence`, key.project, key.document)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var updates [][]byte
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			return nil, err
		}
		updates = append(updates, payload)
	}
	return updates, rows.Err()
}

func documentExists(ctx context.Context, query updateQueries, key documentKey) (bool, error) {
	var exists bool
	err := query.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM syntrofic_tex.document_updates WHERE project_id = $1 AND document_id = $2)`,
		key.project, key.document).Scan(&exists)
	return exists, err
}

func insertUpdate(ctx context.Context, tx *sql.Tx, key documentKey, update []byte) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.document_updates (project_id, document_id, payload)
		VALUES ($1, $2, $3)`, key.project, key.document, update)
	return err
}

func deleteUpdates(ctx context.Context, tx *sql.Tx, key documentKey) error {
	_, err := tx.ExecContext(ctx, `
		DELETE FROM syntrofic_tex.document_updates WHERE project_id = $1 AND document_id = $2`,
		key.project, key.document)
	return err
}
