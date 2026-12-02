package history

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"slices"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/sergi/go-diff/diffmatchpatch"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type fileDiff struct {
	Pathname    string `json:"pathname"`
	NewPathname string `json:"newPathname,omitempty"`
	Operation   string `json:"operation,omitempty"`
	Editable    *bool  `json:"editable,omitempty"`
	DeletedAt   *int64 `json:"deletedAtV,omitempty"`

	before, after entry
}

func fileChanges(from, to snapshot) []fileDiff {
	changes := make([]fileDiff, 0, max(len(from.byPath), len(to.byPath)))
	for _, pathname := range slices.Sorted(maps.Keys(from.byPath)) {
		before := from.byPath[pathname]
		if before.kind == "folder" {
			continue
		}
		after, exists := to.byID[before.id]
		editable := before.kind == "doc"
		item := fileDiff{Pathname: pathname, Editable: &editable, before: before, after: after}
		switch {
		case !exists:
			item.Operation = "removed"
		case pathname != after.pathname:
			item.Operation = "renamed"
			item.NewPathname = after.pathname
		case before.version != after.version || before.hash != after.hash || before.asset != after.asset:
			item.Operation = "edited"
			item.Editable = nil
		}
		changes = append(changes, item)
	}
	for _, pathname := range slices.Sorted(maps.Keys(to.byPath)) {
		after := to.byPath[pathname]
		if _, exists := from.byID[after.id]; exists || after.kind == "folder" {
			continue
		}
		editable := after.kind == "doc"
		changes = append(changes, fileDiff{Pathname: pathname, Operation: "added", Editable: &editable, after: after})
	}
	return changes
}

type deletedFile struct {
	id string
	at int64
}

func deletedFiles(ctx context.Context, tx *sql.Tx, project string, from, to snapshot) ([]deletedFile, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT ON (entry_id) entry_id, until_version - 1
		  FROM syntrofic_tex.history_entries
		 WHERE project_id = $1 AND kind IN ('doc', 'file') AND until_version > $2 AND until_version <= $3
		 ORDER BY entry_id, since_version DESC`, project, from.version, to.version)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var deleted []deletedFile
	for rows.Next() {
		var item deletedFile
		if err := rows.Scan(&item.id, &item.at); err != nil {
			return nil, err
		}
		if to.byID[item.id].id == "" {
			deleted = append(deleted, item)
		}
	}
	return deleted, rows.Err()
}

func treeChanges(ctx context.Context, tx *sql.Tx, project string, from, to snapshot) ([]fileDiff, error) {
	changes := fileChanges(from, to)
	removedIndex := map[string]int{}
	for i, change := range changes {
		if change.Operation == "removed" {
			removedIndex[change.before.id] = i
		}
	}
	deleted, err := deletedFiles(ctx, tx, project, from, to)
	if err != nil {
		return nil, err
	}
	// Most batches that remove several files come from one tree operation.
	// Process all of its descendants against that single prior tree.
	slices.SortFunc(deleted, func(a, b deletedFile) int {
		if a.at < b.at {
			return -1
		}
		if a.at > b.at {
			return 1
		}
		return 0
	})
	var previous snapshot
	for _, deleted := range deleted {
		if previous.byID == nil || previous.version != deleted.at {
			previous, err = readSnapshot(ctx, tx, project, deleted.at)
		}
		if err != nil {
			return nil, err
		}
		file := previous.byID[deleted.id]
		if index, exists := removedIndex[deleted.id]; exists {
			item := &changes[index]
			item.DeletedAt = &deleted.at
			if file.pathname != item.Pathname {
				item.NewPathname = file.pathname
			}
			continue
		}
		editable := file.kind == "doc"
		changes = append(changes, fileDiff{Pathname: file.pathname, Editable: &editable, Operation: "removed", DeletedAt: &deleted.at})
	}
	return changes, nil
}

type changeMeta struct {
	Users  []*user         `json:"users"`
	Start  int64           `json:"start_ts"`
	End    int64           `json:"end_ts"`
	Origin json.RawMessage `json:"origin,omitempty"`
}

func metadata(rev revision) changeMeta {
	return changeMeta{Users: []*user{rev.author}, Start: rev.changed.UnixMilli(), End: rev.changed.UnixMilli(), Origin: rev.origin}
}

type inputRange struct {
	Pathname string
	Document string
	From, To int64
}

type docChange struct {
	Unchanged string      `json:"u,omitempty"`
	Insert    string      `json:"i,omitempty"`
	Delete    string      `json:"d,omitempty"`
	Meta      *changeMeta `json:"meta,omitempty"`
}

func docDiff(ctx context.Context, tx *sql.Tx, project string, input inputRange) (any, error) {
	from, err := readSnapshot(ctx, tx, project, input.From)
	if err != nil {
		return nil, err
	}
	to, err := readSnapshot(ctx, tx, project, input.To)
	if err != nil {
		return nil, err
	}
	file := matchingFile(from, to, input)
	if file.id == "" {
		file, err = transientFile(ctx, tx, project, from, to, input)
		if err != nil {
			return nil, err
		}
	}
	if file.kind == "file" {
		return map[string]bool{"binary": true}, nil
	}
	if file.kind != "doc" {
		return nil, projects.ErrNotFound
	}
	return diffFileRevisions(ctx, tx, project, file.id, input.From, input.To)
}

func transientFile(ctx context.Context, tx *sql.Tx, project string, from, to snapshot, input inputRange) (entry, error) {
	deleted, err := deletedFiles(ctx, tx, project, from, to)
	if err != nil {
		return entry{}, err
	}
	var latest entry
	var at int64
	for _, deleted := range deleted {
		if deleted.at < at || (input.Document != "" && input.Document != deleted.id) {
			continue
		}
		prior, err := readSnapshot(ctx, tx, project, deleted.at)
		if err != nil {
			return entry{}, err
		}
		if file := prior.byID[deleted.id]; (input.Document != "" && file.id == input.Document) || file.pathname == input.Pathname {
			latest, at = file, deleted.at
		}
	}
	return latest, nil
}

func matchingFile(from, to snapshot, input inputRange) entry {
	if input.Document != "" {
		if selected := to.byID[input.Document]; selected.id != "" {
			return selected
		}
		return from.byID[input.Document]
	}
	if selected := to.byPath[input.Pathname]; selected.id != "" {
		return selected
	}
	return from.byPath[input.Pathname]
}

type textPart struct {
	content []rune
	kind    diffmatchpatch.Operation
	meta    *changeMeta
}

func diffFileRevisions(ctx context.Context, tx *sql.Tx, project, id string, from, to int64) ([]docChange, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT e.body, r.changed_at, r.origin, coalesce(u.id, ''), coalesce(u.email, ''),
		       coalesce(u.first_name, ''), coalesce(u.last_name, '')
		  FROM syntrofic_tex.history_entries e
		  JOIN syntrofic_tex.history_revisions r ON (r.project_id, r.version) = (e.project_id, e.since_version)
		  LEFT JOIN syntrofic_tex.users u ON u.id = r.author_id
		 WHERE e.project_id = $1 AND e.entry_id = $2 AND e.kind = 'doc'
		   AND e.since_version <= $4 AND (e.until_version IS NULL OR e.until_version > $3)
		 ORDER BY e.since_version`, project, id, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var previous string
	var parts []textPart
	for rows.Next() {
		var body string
		var rev revision
		var actor user
		var origin []byte
		if err := rows.Scan(&body, &rev.changed, &origin, &actor.ID, &actor.Email, &actor.FirstName, &actor.LastName); err != nil {
			return nil, err
		}
		rev.origin = origin
		if actor.ID != "" {
			rev.author = &actor
		}
		if parts == nil {
			parts = []textPart{{content: []rune(body), kind: diffmatchpatch.DiffEqual}}
		} else if previous != body {
			parts = applyTextDiff(parts, computeEdit(previous, body), metadata(rev))
		}
		previous = body
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	result := make([]docChange, 0, len(parts))
	for _, part := range parts {
		if len(part.content) == 0 {
			continue
		}
		text := string(part.content)
		switch part.kind {
		case diffmatchpatch.DiffEqual:
			result = append(result, docChange{Unchanged: text})
		case diffmatchpatch.DiffInsert:
			result = append(result, docChange{Insert: text, Meta: part.meta})
		case diffmatchpatch.DiffDelete:
			result = append(result, docChange{Delete: text, Meta: part.meta})
		}
	}
	return result, nil
}

// applyTextDiff walks the current live text and retains each older change's
// author. Deleting text inserted inside the selected range cancels the insert.
func applyTextDiff(prior []textPart, edit []diffmatchpatch.Diff, meta changeMeta) []textPart {
	next := make([]textPart, 0, len(prior)+len(edit))
	for _, diff := range edit {
		if diff.Type == diffmatchpatch.DiffInsert {
			for len(prior) > 0 && prior[0].kind == diffmatchpatch.DiffDelete {
				next = append(next, prior[0])
				prior = prior[1:]
			}
			next = append(next, textPart{content: []rune(diff.Text), kind: diffmatchpatch.DiffInsert, meta: &meta})
			continue
		}
		length := utf8.RuneCountInString(diff.Text)
		for length > 0 && len(prior) > 0 {
			part := prior[0]
			if part.kind == diffmatchpatch.DiffDelete {
				next = append(next, part)
				prior = prior[1:]
				continue
			}
			count := min(length, len(part.content))
			if count == len(part.content) {
				prior = prior[1:]
			} else {
				prior[0].content = part.content[count:]
			}
			part.content = part.content[:count]
			switch {
			case diff.Type == diffmatchpatch.DiffEqual:
				next = append(next, part)
			case part.kind == diffmatchpatch.DiffEqual:
				part.kind, part.meta = diffmatchpatch.DiffDelete, &meta
				next = append(next, part)
			}
			length -= count
		}
	}
	return append(next, prior...)
}

func computeEdit(before, after string) []diffmatchpatch.Diff {
	// Bound the work for large or wholly rewritten documents.
	matcher := diffmatchpatch.New()
	matcher.DiffTimeout = 150 * time.Millisecond
	return matcher.DiffMain(before, after, true)
}

func textOperation(before, after string) []any {
	result := make([]any, 0)
	for _, part := range computeEdit(before, after) {
		if part.Text == "" {
			continue
		}
		switch part.Type {
		case diffmatchpatch.DiffEqual:
			result = append(result, len(utf16.Encode([]rune(part.Text))))
		case diffmatchpatch.DiffInsert:
			result = append(result, part.Text)
		case diffmatchpatch.DiffDelete:
			result = append(result, -len(utf16.Encode([]rune(part.Text))))
		}
	}
	return result
}
