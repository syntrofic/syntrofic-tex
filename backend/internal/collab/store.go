// Package collab unifies CRDT document storage, tracked changes, anchored review
// comments, review history snapshots, and project chat.
package collab

import (
	"bytes"
	"container/list"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/persist"
	"github.com/syntrofic/syntrofic-tex/backend/internal/crdt"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

const (
	maxLiveDocBytes     = 2 << 20
	maxMergedStateBytes = 8 << 20
	maxIncrementalRows  = 32
	maxIncrementalBytes = 64 << 10
	maxRequestUpdate    = 8 << 20
	maxCachedDocs       = 256
	cachedDocIdleTTL    = 60 * time.Second
)

var (
	errDocumentName       = errors.New("invalid collaboration document name")
	errCannotEdit         = errors.New("user cannot edit document")
	errUnusableUpdate     = errors.New("document update does not apply to the persisted state")
	ErrTextVersionChanged = errors.New("document version changed")
)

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

// HasDB reports whether Store has an attached database pool.
func (store *Store) HasDB() bool {
	return store != nil && store.db != nil
}

type cachedDoc struct {
	version    int64
	lastSeq    int64
	rowCount   int
	totalBytes int
	state      []byte
	touchedAt  time.Time
}

type cacheEntry struct {
	key documentKey
	doc cachedDoc
}

type docCache struct {
	mu      sync.Mutex
	entries map[documentKey]*list.Element
	lru     *list.List
}

func newDocCache() *docCache {
	return &docCache{
		entries: make(map[documentKey]*list.Element, 64),
		lru:     list.New(),
	}
}

func (s *Store) cache() *docCache {
	s.cacheOnce.Do(func() {
		if s.docs == nil {
			s.docs = newDocCache()
		}
	})
	return s.docs
}

func (s *Store) getCached(key documentKey) (cachedDoc, bool) {
	c := s.cache()
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[key]
	if !ok {
		return cachedDoc{}, false
	}
	entry := elem.Value.(*cacheEntry)
	if time.Since(entry.doc.touchedAt) > cachedDocIdleTTL {
		delete(c.entries, key)
		c.lru.Remove(elem)
		return cachedDoc{}, false
	}
	entry.doc.touchedAt = time.Now()
	c.lru.MoveToFront(elem)
	out := entry.doc
	out.state = append([]byte(nil), entry.doc.state...)
	return out, true
}

func (s *Store) putCached(key documentKey, doc cachedDoc) {
	if len(doc.state) == 0 || doc.rowCount <= 0 {
		return
	}
	doc.state = append([]byte(nil), doc.state...)
	doc.touchedAt = time.Now()

	c := s.cache()
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		elem.Value.(*cacheEntry).doc = doc
		c.lru.MoveToFront(elem)
		return
	}
	for len(c.entries) >= maxCachedDocs {
		tail := c.lru.Back()
		if tail == nil {
			break
		}
		evicted := tail.Value.(*cacheEntry)
		delete(c.entries, evicted.key)
		c.lru.Remove(tail)
	}
	elem := c.lru.PushFront(&cacheEntry{key: key, doc: doc})
	c.entries[key] = elem
}

func (s *Store) evictCached(key documentKey) {
	c := s.cache()
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		delete(c.entries, key)
		c.lru.Remove(elem)
	}
}

// Seed stores the initial editor contents exactly once, before any client
// receives or writes an update.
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
	_, content, err := projects.ReadDocEntryMeta(ctx, tx, key.project, key.document)
	if err != nil {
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

type CommitResult struct {
	Sequence       int64
	Version        int64
	Before         string
	After          string
	Changed        bool
	Update         []byte
	Tracked        []TrackedRef
	TrackedChanged bool
}

type EditorUpdateMode struct {
	Undo  bool `json:"undo"`
	Track bool `json:"track"`
}

// Commit validates and stores an update, returning its log sequence number.
func (store *Store) Commit(ctx context.Context, name, userID string, update []byte) (sequence int64, err error) {
	result, err := store.CommitUpdate(ctx, name, userID, update)
	return result.Sequence, err
}

// CommitUpdate commits a CRDT update without tracking hints.
func (store *Store) CommitUpdate(ctx context.Context, name, userID string, update []byte) (result CommitResult, err error) {
	return store.CommitEditorUpdate(ctx, name, userID, update, EditorUpdateMode{})
}

// CommitEditorUpdate commits CRDT updates along with any tracked ranges.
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
		ranges, err := LoadTrackedRefs(ctx, tx, key.project, key.document)
		if err != nil {
			return nil, err
		}
		changes := ResolveTrackedRefs(ranges, meta.doc, meta.text)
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
		operations := crdt.FromDelta(utf16.Encode([]rune(before)), delta)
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

// ApplyTextOperations accepts legacy UTF-16 OT operations at version and returns the Yjs update bytes.
func (store *Store) ApplyTextOperations(ctx context.Context, name, userID string, version int64, operations []crdt.Operation) ([]byte, error) {
	result, err := store.CommitTextOperations(ctx, name, userID, version, operations)
	return result.Update, err
}

// CommitTextOperations accepts legacy UTF-16 OT operations pinned at version.
func (store *Store) CommitTextOperations(ctx context.Context, name, userID string, version int64, operations []crdt.Operation) (result CommitResult, err error) {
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
		refs, err := LoadTrackedRefs(ctx, tx, key.project, key.document)
		if err != nil {
			return nil, err
		}
		changes := ResolveTrackedRefs(refs, meta.doc, meta.text)
		meta.doc.OnUpdate(func(update []byte, _ any) { result.Update = append([]byte(nil), update...) })
		change := meta.doc.WriteTxn()
		err = crdt.Apply(change, meta.text, operations)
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

// ReadState reads the document version and merged update bytes from one snapshot.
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
	version, _, err := projects.ReadDocEntryMeta(ctx, tx, key.project, key.document)
	if errors.Is(err, projects.ErrNotFound) {
		return 0, nil, persist.ErrUnknownDocument
	}
	if err != nil {
		return 0, nil, err
	}
	var maxSeq int64
	var count int
	if err := tx.QueryRowContext(ctx, `
		SELECT coalesce(max(sequence), 0), count(sequence)
		  FROM syntrofic_tex.document_updates
		 WHERE project_id = $1 AND document_id = $2`, key.project, key.document).Scan(&maxSeq, &count); err != nil {
		return 0, nil, err
	}
	if count == 0 {
		return 0, nil, persist.ErrUnknownDocument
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
	action := projects.ActionEditContent
	if allowReview {
		action = projects.ActionEditOrReviewContent
	}
	grant, err := projects.AuthorizeActionTx(ctx, tx, key.project, userID, action, projects.ProjectNoLock)
	if errors.Is(err, projects.ErrForbidden) || errors.Is(err, projects.ErrNotFound) {
		return "", errCannotEdit
	}
	return grant.Role, err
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
	text *ygo.Text, priorCount int, changes []TrackedChange, ops []crdt.Operation, result *CommitResult,
) error {
	if len(ops) == 0 {
		return nil
	}
	enabled, author, err := TrackingMode(ctx, tx, key.project, userID, role)
	if err != nil {
		return err
	}
	enabled = enabled || mode.Track
	if priorCount == 0 && !enabled {
		return nil
	}
	changes = AdvanceTrackedChanges(changes, ops, author, time.Now(), enabled, mode.Undo)
	result.Tracked, err = SaveTrackedChanges(ctx, tx, key.project, key.document, text, changes)
	result.TrackedChanged = err == nil
	return err
}

func saveMaterialized(ctx context.Context, tx *sql.Tx, key documentKey, userID, content string, merged []byte) (int64, error) {
	return writeMaterialized(ctx, tx, key, userID, content, merged, true)
}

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
	var err error
	state.version, state.body, err = projects.ReadDocEntryMeta(ctx, tx, key.project, key.document)
	if err != nil {
		return lockedDocState{}, err
	}
	if err := tx.QueryRowContext(ctx, `
		SELECT coalesce(max(sequence), 0), count(sequence), coalesce(sum(octet_length(payload)), 0)
		  FROM syntrofic_tex.document_updates
		 WHERE project_id = $1 AND document_id = $2`,
		key.project, key.document).Scan(&state.lastSeq, &state.rowCount, &state.totalBytes); err != nil {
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
		if err := postgres.SetLocal(ctx, tx, "syntrofic_tex.changed_entry_id", key.document); err != nil {
			return 0, 0, 0, err
		}
	}
	if err := projects.WriteMaterializedDocTx(ctx, tx, key.project, key.document, content, userID, true); err != nil {
		return 0, 0, 0, err
	}
	return persistUpdatesTx(ctx, tx, key, meta, deltaUpdate, merged)
}

func writeMaterialized(ctx context.Context, tx *sql.Tx, key documentKey, userID, content string, merged []byte, advanceProject bool) (int64, error) {
	if len(merged) > maxMergedStateBytes || len(content) > maxLiveDocBytes || strings.ContainsRune(content, 0) {
		return 0, errUnusableUpdate
	}
	if err := projects.WriteMaterializedDocTx(ctx, tx, key.project, key.document, content, userID, advanceProject); err != nil {
		return 0, err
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

	if err := projects.LockDocEntryForWriteTx(ctx, tx, key.project, key.document); err != nil {
		store.evictCached(key)
		if errors.Is(err, projects.ErrNotFound) {
			return persist.ErrUnknownDocument
		}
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

func loadUpdates(ctx context.Context, query postgres.DBTX, key documentKey) ([][]byte, error) {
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

func documentExists(ctx context.Context, query postgres.DBTX, key documentKey) (bool, error) {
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

// UpdatePublisher broadcasts committed document updates to connected sockets.
type UpdatePublisher func(ctx context.Context, projectID, documentID, author string, result CommitResult)

// RegisterDocumentRoutes mounts HTTP collaboration binary state/update endpoints.
func RegisterDocumentRoutes(mux *http.ServeMux, store *Store, projectService *projects.Service, userID func(*http.Request) (string, bool), publish ...UpdatePublisher) {
	const route = " /api/project/{projectID}/doc/{documentID}/collaboration"
	mux.HandleFunc("GET"+route, func(w http.ResponseWriter, r *http.Request) {
		name, _, ok := prepareDocument(w, r, store, projectService, userID, false)
		if !ok {
			return
		}
		updates, err := store.GetUpdates(r.Context(), name)
		if err != nil {
			http.Error(w, "document state is unavailable", http.StatusServiceUnavailable)
			return
		}
		state, err := persist.MergeUpdates(updates)
		if err != nil {
			http.Error(w, "document state is unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(state)
	})
	mux.HandleFunc("POST"+route, func(w http.ResponseWriter, r *http.Request) {
		name, user, ok := prepareDocument(w, r, store, projectService, userID, true)
		if !ok {
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestUpdate)
		update, err := io.ReadAll(r.Body)
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(w, "document update is too large", http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, "invalid request body", http.StatusBadRequest)
			}
			return
		}
		projectID, documentID := r.PathValue("projectID"), r.PathValue("documentID")
		unlock := projectService.LockProjectEvents(projectID)
		defer unlock()
		result, err := store.CommitUpdate(r.Context(), name, user, update)
		switch {
		case errors.Is(err, errCannotEdit):
			http.Error(w, "cannot edit this document", http.StatusForbidden)
		case errors.Is(err, errUnusableUpdate):
			http.Error(w, "document update needs a fresh state", http.StatusConflict)
		case errors.Is(err, persist.ErrUnknownDocument):
			http.NotFound(w, r)
		case err != nil:
			http.Error(w, "document update was not saved", http.StatusServiceUnavailable)
		default:
			if result.Changed || result.TrackedChanged || len(result.Update) > 0 {
				for _, fn := range publish {
					if fn != nil {
						fn(r.Context(), projectID, documentID, user, result)
					}
				}
			}
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Document-Sequence", strconv.FormatInt(result.Sequence, 10))
			w.WriteHeader(http.StatusNoContent)
		}
	})
}

func prepareDocument(w http.ResponseWriter, r *http.Request, store *Store, projectService *projects.Service,
	userID func(*http.Request) (string, bool), write bool,
) (name, user string, ok bool) {
	user, ok = userID(r)
	if !ok {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return "", "", false
	}
	projectID, documentID := r.PathValue("projectID"), r.PathValue("documentID")
	document, err := projectService.ReadDocument(r.Context(), user, projectID, documentID)
	if err != nil {
		if errors.Is(err, projects.ErrForbidden) || errors.Is(err, projects.ErrNotFound) || errors.Is(err, projects.ErrInvalid) {
			http.NotFound(w, r)
		} else {
			http.Error(w, "document state is unavailable", http.StatusServiceUnavailable)
		}
		return "", "", false
	}

	if write && document.Role != "owner" && document.Role != "readAndWrite" && document.Role != "review" {
		http.Error(w, "cannot edit this document", http.StatusForbidden)
		return "", "", false
	}
	name = Name(projectID, documentID)
	if err := store.Seed(r.Context(), name); err != nil {
		http.Error(w, "document state is unavailable", http.StatusServiceUnavailable)
		return "", "", false
	}
	return name, user, true
}
