package collaboration

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/Deln0r/ygo"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/textops"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/tracked"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/reviewhistory"
)

func (store *Store) TrackedChanges(ctx context.Context, name string) ([]tracked.Ref, error) {
	key, err := parseName(name)
	if err != nil {
		return nil, err
	}
	return tracked.Load(ctx, store.db, key.project, key.document)
}

// ResolveChanges accepts tracked marks or rejects them by applying their
// inverses to the same ygo document. The operation has editor permissions
// and one transaction even when accepting or rejecting multiple marks.
func (store *Store) ResolveChanges(ctx context.Context, name, actor string, ids []string, reject bool) (result CommitResult, err error) {
	err = store.writeWithCache(ctx, name, func(tx *sql.Tx, key documentKey) (*cachedDoc, error) {
		if _, err := projects.AuthorizeProjectTx(ctx, tx, key.project, actor, projects.AccessOptions{
			LockMember:         true,
			ForbidLegacyMember: true,
			NonMemberErr:       errCannotEdit,
			LegacyMemberErr:    projects.ErrForbidden,
			Allowed:            func(r string) bool { return r == "owner" || r == "readAndWrite" },
		}); err != nil {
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
		refs, err := tracked.Load(ctx, tx, key.project, key.document)
		if err != nil || len(refs) == 0 {
			return nil, err
		}
		changes := tracked.Resolve(refs, meta.doc, meta.text)
		selectedIDs := make(map[string]struct{}, len(ids))
		for _, id := range ids {
			selectedIDs[id] = struct{}{}
		}
		selected := make([]tracked.Change, 0, len(ids))
		remaining := make([]tracked.Change, 0, len(changes))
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
			ops := rejectOperations(selected)
			meta.doc.OnUpdate(func(update []byte, _ any) { result.Update = append([]byte(nil), update...) })
			change := meta.doc.WriteTxn()
			err = textops.Apply(change, meta.text, ops)
			change.Commit()
			if err != nil {
				return nil, err
			}
			result.After = meta.text.String()
			if result.After != result.Before {
				if err := setChangedEntryID(ctx, tx, key.document); err != nil {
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
			remaining = tracked.Advance(remaining, ops, actor, time.Now(), false, false)
		}
		result.Tracked, err = tracked.Save(ctx, tx, key.project, key.document, meta.text, remaining)
		if err != nil {
			return nil, err
		}
		result.TrackedChanged = true
		if !result.Changed {
			if err := reviewhistory.RecordRevision(ctx, tx, key.project, actor); err != nil {
				return nil, err
			}
		}
		return nextCache, nil
	})
	return result, err
}

// rejectOperations constructs simultaneous inverses from one stored version.
// Deletions are split at restoration points so an adjacent or nested restore
// cannot get accidentally consumed by a rejected insertion.
func rejectOperations(selected []tracked.Change) []textops.Operation {
	restore := map[int][]string{}
	for _, change := range selected {
		op := change.Op
		if op.Delete != nil {
			restore[op.Position] = append(restore[op.Position], *op.Delete)
		}
	}
	points := slices.Sorted(maps.Keys(restore))
	ops := make([]textops.Operation, 0, len(selected))
	for _, position := range points {
		content := strings.Join(restore[position], "")
		ops = append(ops, textops.Operation{Position: position, Insert: &content})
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
			ops = append(ops, textops.Operation{Position: start, Delete: &content})
			start = point
		}
		content := string(utf16.Decode(units[start-op.Position:]))
		ops = append(ops, textops.Operation{Position: start, Delete: &content})
	}
	slices.SortStableFunc(ops, func(a, b textops.Operation) int {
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
