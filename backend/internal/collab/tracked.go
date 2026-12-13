package collab

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/Deln0r/ygo"
	"github.com/syntrofic/syntrofic-tex/backend/internal/crdt"
	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

const trackedGuestsKey = "__guests__"

type TrackedMetadata struct {
	Author string    `json:"user_id"`
	At     time.Time `json:"ts"`
}

type TrackedChange struct {
	ID       string          `json:"id"`
	Op       crdt.Operation  `json:"op"`
	Metadata TrackedMetadata `json:"metadata"`
}

type TrackedRef struct {
	ID       string          `json:"id"`
	Anchor   crdt.Range      `json:"anchor"`
	Delete   *string         `json:"deleted,omitempty"`
	Metadata TrackedMetadata `json:"metadata"`
}

type anchoredRecord struct {
	ID      string    `json:"id"`
	Ordinal int       `json:"ordinal"`
	Author  string    `json:"author"`
	At      time.Time `json:"at"`
	Start   string    `json:"start"`
	End     string    `json:"end"`
	Deleted *string   `json:"deleted"`
}

// AdvanceTrackedChanges transforms pending changes through the merged CRDT's exact edits.
func AdvanceTrackedChanges(changes []TrackedChange, edits []crdt.Operation, author string, at time.Time, track, undo bool) []TrackedChange {
	metadata := TrackedMetadata{Author: author, At: at.UTC()}
	for _, edit := range edits {
		switch {
		case edit.Insert != nil && *edit.Insert != "":
			changes = advanceTrackedInsert(changes, edit.Position, *edit.Insert, metadata, track, undo)
		case edit.Delete != nil && *edit.Delete != "":
			changes = advanceTrackedDelete(changes, edit.Position, *edit.Delete, metadata, track)
		}
	}
	return changes
}

func advanceTrackedInsert(changes []TrackedChange, position int, insertion string, meta TrackedMetadata, track, undo bool) []TrackedChange {
	length := kernel.UTF16Len(insertion)
	next := make([]TrackedChange, 0, len(changes)+2)
	pending := insertion
	restored := false
	for _, change := range changes {
		start, op := change.Op.Position, change.Op
		switch {
		case op.Delete != nil:
			if !restored && undo && position == start && strings.HasPrefix(*op.Delete, insertion) {
				update := utf16.Encode([]rune(*op.Delete))
				if len(update) > length {
					change.Op.Delete = utf16Ptr(update[length:])
					change.Op.Position += length
					next = append(next, change)
				}
				pending = ""
				restored = true
				break
			}
			if position <= start {
				change.Op.Position += length
			}
			next = append(next, change)
		default:
			end := start + kernel.UTF16Len(*op.Insert)
			switch {
			case position <= start:
				change.Op.Position += length
				next = append(next, change)
			case position < end:
				encoded := utf16.Encode([]rune(*op.Insert))
				left := position - start
				change.Op.Insert = utf16Ptr(encoded[:left])
				next = append(next, change)
				right := change
				right.ID = kernel.NewObjectID()
				right.Op.Insert = utf16Ptr(encoded[left:])
				right.Op.Position = position + length
				next = append(next, right)
			default:
				next = append(next, change)
			}
		}
	}
	if track && pending != "" {
		next = append(next, TrackedChange{ID: kernel.NewObjectID(), Op: crdt.Operation{Position: position, Insert: &pending}, Metadata: meta})
	}
	return sortAndMergeTracked(next)
}

func advanceTrackedDelete(changes []TrackedChange, position int, removed string, meta TrackedMetadata, track bool) []TrackedChange {
	deleted := utf16.Encode([]rune(removed))
	end := position + len(deleted)
	next := make([]TrackedChange, 0, len(changes)+1)
	var canceled []trackedSpan
	var overlaps []overlappingDelete
	for _, change := range changes {
		start, op := change.Op.Position, change.Op
		if op.Delete != nil {
			switch {
			case track && position <= start && start <= end:
				change.Op.Position = position
				overlaps = append(overlaps, overlappingDelete{start - position, change})
				continue
			case end <= start:
				change.Op.Position -= len(deleted)
			case position <= start:
				change.Op.Position = position
			}
			next = append(next, change)
			continue
		}
		content := utf16.Encode([]rune(*op.Insert))
		finish := start + len(content)
		switch {
		case end <= start:
			change.Op.Position -= len(deleted)
		case position < finish:
			from, to := max(start, position), min(finish, end)
			canceled = append(canceled, trackedSpan{from - position, to - position})
			content = append(content[:from-start], content[to-start:]...)
			if len(content) == 0 {
				continue
			}
			change.Op.Insert = utf16Ptr(content)
			change.Op.Position = min(start, position)
		}
		next = append(next, change)
	}
	if track {
		from := 0
		for _, overlap := range overlaps {
			next = appendNewDeletion(next, position, withoutTrackedSpans(deleted, canceled, from, overlap.offset), meta)
			next = append(next, overlap.change)
			from = overlap.offset
		}
		next = appendNewDeletion(next, position, withoutTrackedSpans(deleted, canceled, from, len(deleted)), meta)
	}
	return sortAndMergeTracked(next)
}

type trackedSpan struct{ from, to int }

type overlappingDelete struct {
	offset int
	change TrackedChange
}

func withoutTrackedSpans(content []uint16, canceled []trackedSpan, from, to int) []uint16 {
	var retained []uint16
	for _, span := range canceled {
		if span.to <= from || span.from >= to {
			continue
		}
		if span.from > from {
			retained = append(retained, content[from:span.from]...)
		}
		from = min(to, span.to)
	}
	return append(retained, content[from:to]...)
}

func appendNewDeletion(changes []TrackedChange, position int, content []uint16, meta TrackedMetadata) []TrackedChange {
	if len(content) == 0 {
		return changes
	}
	return append(changes, TrackedChange{ID: kernel.NewObjectID(), Op: crdt.Operation{Position: position, Delete: utf16Ptr(content)}, Metadata: meta})
}

func sortAndMergeTracked(changes []TrackedChange) []TrackedChange {
	slices.SortStableFunc(changes, func(a, b TrackedChange) int {
		if order := cmp.Compare(a.Op.Position, b.Op.Position); order != 0 {
			return order
		}
		switch {
		case a.Op.Delete != nil && b.Op.Insert != nil:
			return -1
		case a.Op.Insert != nil && b.Op.Delete != nil:
			return 1
		default:
			return 0
		}
	})
	next := changes[:0]
	for _, change := range changes {
		if len(next) > 0 {
			last := &next[len(next)-1]
			if last.Metadata.Author == change.Metadata.Author {
				switch {
				case last.Op.Insert != nil && change.Op.Insert != nil && last.Op.Position+kernel.UTF16Len(*last.Op.Insert) == change.Op.Position:
					value := *last.Op.Insert + *change.Op.Insert
					last.Op.Insert = &value
					continue
				case last.Op.Delete != nil && change.Op.Delete != nil && last.Op.Position == change.Op.Position:
					value := *last.Op.Delete + *change.Op.Delete
					last.Op.Delete = &value
					continue
				}
			}
		}
		next = append(next, change)
	}
	return next
}

func utf16Ptr(encoded []uint16) *string {
	value := string(utf16.Decode(encoded))
	return &value
}

func LoadTrackedRefs(ctx context.Context, db postgres.DBTX, project, document string) ([]TrackedRef, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id, anchor_start, anchor_end, deleted_text, coalesce(author_id, ''), created_at
		  FROM syntrofic_tex.review_changes
		 WHERE (project_id, document_id) = ($1, $2) ORDER BY ordinal`, project, document)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	changes := []TrackedRef{}
	for rows.Next() {
		var item TrackedRef
		if err := rows.Scan(&item.ID, &item.Anchor.Start, &item.Anchor.End, &item.Delete,
			&item.Metadata.Author, &item.Metadata.At); err != nil {
			return nil, err
		}
		changes = append(changes, item)
	}
	return changes, rows.Err()
}

func ResolveTrackedRefs(refs []TrackedRef, doc *ygo.Doc, text *ygo.Text) []TrackedChange {
	changes := make([]TrackedChange, 0, len(refs))
	for _, ref := range refs {
		position, content, err := ref.Anchor.Resolve(doc, text)
		if err != nil || (ref.Delete == nil && content == "") {
			continue
		}
		operation := crdt.Operation{Position: position, Delete: ref.Delete}
		if ref.Delete == nil {
			operation.Insert = &content
		}
		changes = append(changes, TrackedChange{ID: ref.ID, Op: operation, Metadata: ref.Metadata})
	}
	return changes
}

// AnchorTrackedChanges represents each tracked operation as a stable position on a text replica.
func AnchorTrackedChanges(text *ygo.Text, changes []TrackedChange) ([]TrackedRef, error) {
	refs := make([]TrackedRef, 0, len(changes))
	for _, change := range changes {
		var anchor crdt.Range
		var err error
		if change.Op.Insert != nil {
			anchor, err = crdt.CreateRange(text, change.Op.Position, change.Op.Position+kernel.UTF16Len(*change.Op.Insert))
		} else {
			anchor, err = crdt.CreatePoint(text, change.Op.Position)
		}
		if err != nil {
			return nil, err
		}
		refs = append(refs, TrackedRef{ID: change.ID, Anchor: anchor, Delete: change.Op.Delete, Metadata: change.Metadata})
	}
	return refs, nil
}

// SaveTrackedChanges replaces the document's tracked ranges while holding tx.
func SaveTrackedChanges(ctx context.Context, tx *sql.Tx, project, document string, text *ygo.Text, changes []TrackedChange) ([]TrackedRef, error) {
	refs, err := AnchorTrackedChanges(text, changes)
	if err != nil {
		return nil, err
	}
	records := make([]anchoredRecord, 0, len(refs))
	for i, ref := range refs {
		records = append(records, anchoredRecord{ID: ref.ID, Ordinal: i, Author: ref.Metadata.Author,
			At: ref.Metadata.At, Start: ref.Anchor.Start, End: ref.Anchor.End, Deleted: ref.Delete})
	}
	payload, err := json.Marshal(records)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM syntrofic_tex.review_changes WHERE (project_id, document_id) = ($1, $2)`, project, document); err != nil {
		return nil, err
	}
	if len(records) != 0 {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO syntrofic_tex.review_changes
			    (project_id, document_id, id, ordinal, author_id, created_at, anchor_start, anchor_end, deleted_text)
			SELECT $1, $2, id, ordinal, NULLIF(author, ''), "at", start, "end", deleted
			  FROM jsonb_to_recordset($3::jsonb) AS item
			      (id text, ordinal integer, author text, "at" timestamptz, start text, "end" text, deleted text)`,
			project, document, payload)
	}
	return refs, err
}

func ConfiguredTracking(ctx context.Context, db postgres.DBTX, project string) (map[string]bool, error) {
	values := map[string]bool{}
	var data []byte
	err := db.QueryRowContext(ctx, `
		SELECT enabled FROM syntrofic_tex.review_tracking_settings WHERE project_id = $1`, project).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return values, nil
	}
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(data, &values)
	return values, err
}

func TrackingSettings(ctx context.Context, db postgres.DBTX, project string) (map[string]bool, error) {
	values, err := ConfiguredTracking(ctx, db, project)
	if err != nil {
		return nil, err
	}
	roles, err := projects.ListDirectMemberRoles(ctx, db, project)
	if err != nil {
		return nil, err
	}
	current := map[string]bool{}
	if values[trackedGuestsKey] {
		current[trackedGuestsKey] = true
	}
	for id, role := range roles {
		if role == "review" || values[id] {
			current[id] = true
		}
	}
	return current, nil
}

// SetTrackingSettings persists project-wide tracked changes flags inside tx.
func SetTrackingSettings(ctx context.Context, tx *sql.Tx, project string, members map[string]bool, guest *bool) (map[string]bool, error) {
	values, err := ConfiguredTracking(ctx, tx, project)
	if err != nil {
		return nil, err
	}
	guestEnabled := values[trackedGuestsKey]
	if members != nil {
		values = map[string]bool{}
		for id, enabled := range members {
			if enabled {
				values[id] = true
			}
		}
	}
	if guest != nil {
		guestEnabled = *guest
	}
	if guestEnabled {
		values[trackedGuestsKey] = true
	} else {
		delete(values, trackedGuestsKey)
	}
	data, err := json.Marshal(values)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.review_tracking_settings (project_id, enabled) VALUES ($1, $2)
		ON CONFLICT (project_id) DO UPDATE SET enabled = EXCLUDED.enabled`, project, data); err != nil {
		return nil, err
	}
	return TrackingSettings(ctx, tx, project)
}

// TrackingMode determines whether edits by user should be tracked and which author ID to record.
func TrackingMode(ctx context.Context, tx *sql.Tx, project, user, role string) (bool, string, error) {
	anonymous, err := iam.IsGuestUser(ctx, tx, user)
	if err != nil {
		return false, "", err
	}
	values, err := ConfiguredTracking(ctx, tx, project)
	if err != nil {
		return false, "", err
	}
	if anonymous {
		return role == "review" || values[trackedGuestsKey], "", nil
	}
	return role == "review" || values[user], user, nil
}

func (store *Store) TrackSettings(ctx context.Context, project string) (map[string]bool, error) {
	return TrackingSettings(ctx, store.db, project)
}

func (store *Store) TrackedChanges(ctx context.Context, name string) ([]TrackedRef, error) {
	key, err := parseName(name)
	if err != nil {
		return nil, err
	}
	return LoadTrackedRefs(ctx, store.db, key.project, key.document)
}

// ResolveChanges accepts tracked marks or rejects them by applying their inverses.
func (store *Store) ResolveChanges(ctx context.Context, name, actor string, ids []string, reject bool) (result CommitResult, err error) {
	err = store.writeWithCache(ctx, name, func(tx *sql.Tx, key documentKey) (*cachedDoc, error) {
		if _, err := projects.AuthorizeActionTx(ctx, tx, key.project, actor, projects.ActionResolveTrackedChanges, projects.ProjectNoLock); err != nil {
			if errors.Is(err, projects.ErrNotFound) {
				return nil, errCannotEdit
			}
			return nil, err
		}
		meta, err := store.loadLockedDoc(ctx, tx, key)
		if err != nil {
			return nil, err
		}
		result.Version, result.Before = meta.version, meta.body
		refs, err := LoadTrackedRefs(ctx, tx, key.project, key.document)
		if err != nil || len(refs) == 0 {
			return nil, err
		}
		changes := ResolveTrackedRefs(refs, meta.doc, meta.text)
		selectedIDs := make(map[string]struct{}, len(ids))
		for _, id := range ids {
			selectedIDs[id] = struct{}{}
		}
		selected := make([]TrackedChange, 0, len(ids))
		remaining := make([]TrackedChange, 0, len(changes))
		for _, mark := range changes {
			if _, ok := selectedIDs[mark.ID]; ok {
				selected = append(selected, mark)
			} else {
				remaining = append(remaining, mark)
			}
		}
		if len(selected) == 0 {
			return nil, nil
		}
		var nextCache *cachedDoc
		if reject {
			ops := rejectTrackedOperations(selected)
			meta.doc.OnUpdate(func(update []byte, _ any) { result.Update = append([]byte(nil), update...) })
			change := meta.doc.WriteTxn()
			err = crdt.Apply(change, meta.text, ops)
			change.Commit()
			if err != nil {
				return nil, err
			}
			result.After = meta.text.String()
			if result.After != result.Before {
				if err := postgres.SetLocal(ctx, tx, "syntrofic_tex.changed_entry_id", key.document); err != nil {
					return nil, err
				}
				merged := ygo.EncodeStateAsUpdate(meta.doc)
				result.Sequence, err = saveMaterialized(ctx, tx, key, actor, result.After, merged)
				if err != nil {
					return nil, err
				}
				result.Changed = true
				result.Version++
				nextCache = &cachedDoc{
					version:    result.Version,
					lastSeq:    result.Sequence,
					rowCount:   1,
					totalBytes: len(merged),
					state:      merged,
				}
			}
			remaining = AdvanceTrackedChanges(remaining, ops, actor, time.Now(), false, false)
		}
		result.Tracked, err = SaveTrackedChanges(ctx, tx, key.project, key.document, meta.text, remaining)
		if err != nil {
			return nil, err
		}
		result.TrackedChanged = true
		if !result.Changed {
			if err := RecordReviewRevision(ctx, tx, key.project, actor); err != nil {
				return nil, err
			}
		}
		return nextCache, nil
	})
	return result, err
}

func rejectTrackedOperations(selected []TrackedChange) []crdt.Operation {
	restore := map[int][]string{}
	for _, change := range selected {
		op := change.Op
		if op.Delete != nil {
			restore[op.Position] = append(restore[op.Position], *op.Delete)
		}
	}
	points := slices.Sorted(maps.Keys(restore))
	ops := make([]crdt.Operation, 0, len(selected))
	for _, position := range points {
		content := strings.Join(restore[position], "")
		ops = append(ops, crdt.Operation{Position: position, Insert: &content})
	}
	for _, change := range selected {
		op := change.Op
		if op.Insert == nil {
			continue
		}
		units := utf16.Encode([]rune(*op.Insert))
		start, end := op.Position, op.Position+len(units)
		for _, point := range points {
			if point <= start || point >= end {
				continue
			}
			content := string(utf16.Decode(units[start-op.Position : point-op.Position]))
			ops = append(ops, crdt.Operation{Position: start, Delete: &content})
			start = point
		}
		content := string(utf16.Decode(units[start-op.Position:]))
		ops = append(ops, crdt.Operation{Position: start, Delete: &content})
	}
	slices.SortStableFunc(ops, func(a, b crdt.Operation) int {
		if byPosition := cmp.Compare(b.Position, a.Position); byPosition != 0 {
			return byPosition
		}
		if a.Delete != nil && b.Insert != nil {
			return -1
		}
		if a.Insert != nil && b.Delete != nil {
			return 1
		}
		return 0
	})
	return ops
}
