package collab

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"time"
	"unicode/utf16"

	"github.com/Deln0r/ygo"
	"github.com/syntrofic/syntrofic-tex/backend/internal/crdt"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type HistoryReviewComment struct {
	ID       string
	Author   string
	Created  time.Time
	Resolved bool
	Position int
	Length   int
}

type HistoryReviewRanges struct {
	Since    int64
	Comments []HistoryReviewComment
	Changes  []TrackedChange
}

func (r HistoryReviewRanges) Empty() bool {
	return len(r.Comments) == 0 && len(r.Changes) == 0
}

type anchoredComment struct {
	HistoryReviewComment
	Anchor crdt.Range
}

// ReadHistoryReviewRanges resolves an immutable range snapshot on the historical text replica.
func ReadHistoryReviewRanges(ctx context.Context, tx *sql.Tx, project string, version int64, document string) (map[string]HistoryReviewRanges, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT h.document_id, h.since_version, h.comments, h.changes,
		       (SELECT jsonb_agg(encode(payload, 'base64') ORDER BY ordinal)
		          FROM unnest(d.updates) WITH ORDINALITY AS t(payload, ordinal))
		  FROM syntrofic_tex.history_review_ranges h
		  JOIN syntrofic_tex.history_review_documents d
		    ON (d.project_id, d.document_id, d.document_version) = (h.project_id, h.document_id, h.document_version)
		 WHERE h.project_id = $1 AND h.since_version <= $2 AND (h.until_version IS NULL OR h.until_version > $2)
		   AND ($3 = '' OR h.document_id = $3)`, project, version, document)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string]HistoryReviewRanges{}
	for rows.Next() {
		var id string
		var item HistoryReviewRanges
		var comments, changes, updates []byte
		if err := rows.Scan(&id, &item.Since, &comments, &changes, &updates); err != nil {
			return nil, err
		}
		if err := item.resolve(comments, changes, updates); err != nil {
			return nil, err
		}
		result[id] = item
	}
	return result, rows.Err()
}

func (r *HistoryReviewRanges) resolve(comments, changes, updates []byte) error {
	var anchored []anchoredComment
	var refs []TrackedRef
	var buffers [][]byte
	if err := json.Unmarshal(comments, &anchored); err != nil {
		return err
	}
	if err := json.Unmarshal(changes, &refs); err != nil {
		return err
	}
	if err := json.Unmarshal(updates, &buffers); err != nil {
		return err
	}
	doc := ygo.NewDoc()
	for _, update := range buffers {
		if err := ygo.ApplyUpdate(doc, update); err != nil {
			return err
		}
	}
	text := ygo.NewText(doc, "latex")
	r.Changes = ResolveTrackedRefs(refs, doc, text)
	for _, a := range anchored {
		position, content, err := a.Anchor.Resolve(doc, text)
		if err == nil && content != "" {
			a.Position, a.Length = position, len(utf16.Encode([]rune(content)))
		}
		r.Comments = append(r.Comments, a.HistoryReviewComment)
	}
	return nil
}

// RecordReviewRevision archives a change to a document's review ranges (such as
// resolving a thread) even when it does not change its compiled text.
func RecordReviewRevision(ctx context.Context, tx *sql.Tx, project, actor string) error {
	return projects.BumpRevisionTx(ctx, tx, project, actor)
}

type wireRange struct {
	Position int `json:"pos"`
	Length   int `json:"length"`
}

type wireComment struct {
	ID       string      `json:"id"`
	Ranges   []wireRange `json:"ranges"`
	Resolved bool        `json:"resolved,omitempty"`
}

type wireTracking struct {
	Kind   string  `json:"type"`
	UserID *string `json:"userId"`
	At     string  `json:"ts"`
}

type wireTrackedChange struct {
	Range    wireRange    `json:"range"`
	Tracking wireTracking `json:"tracking"`
}

// RawDocument returns the upstream history file format. Pending deletions
// are part of its underlying snapshot text, but readers filter them out.
func (r HistoryReviewRanges) RawDocument(body string) map[string]any {
	if r.Empty() {
		return map[string]any{"content": body}
	}
	visible := utf16.Encode([]rune(body))
	var ghosts []TrackedChange
	for _, mark := range r.Changes {
		if mark.Op.Delete != nil && mark.Op.Position >= 0 && mark.Op.Position <= len(visible) {
			ghosts = append(ghosts, mark)
		}
	}
	slices.SortStableFunc(ghosts, func(a, b TrackedChange) int {
		return cmp.Compare(a.Op.Position, b.Op.Position)
	})
	changes := []wireTrackedChange{}
	expanded := make([]uint16, 0, len(visible))
	var cursor int
	for _, mark := range ghosts {
		point := mark.Op.Position
		expanded = append(expanded, visible[cursor:point]...)
		payload := utf16.Encode([]rune(*mark.Op.Delete))
		changes = append(changes, wireChange(mark, "delete", len(expanded), len(payload)))
		expanded = append(expanded, payload...)
		cursor = point
	}
	expanded = append(expanded, visible[cursor:]...)

	positionAt := func(position int, includeAtPoint bool) int {
		offset := 0
		for _, ghost := range ghosts {
			if ghost.Op.Position < position || (includeAtPoint && ghost.Op.Position == position) {
				offset += len(utf16.Encode([]rune(*ghost.Op.Delete)))
			}
		}
		return position + offset
	}
	for _, mark := range r.Changes {
		if mark.Op.Insert == nil {
			continue
		}
		from := mark.Op.Position
		to := from + len(utf16.Encode([]rune(*mark.Op.Insert)))
		if from < 0 || to > len(visible) {
			continue
		}
		for _, ghost := range ghosts {
			point := ghost.Op.Position
			if from < point && point < to {
				changes = append(changes, wireChange(mark, "insert", positionAt(from, true), point-from))
				from = point
			}
		}
		changes = append(changes, wireChange(mark, "insert", positionAt(from, true), to-from))
	}
	slices.SortFunc(changes, func(a, b wireTrackedChange) int {
		return cmp.Compare(a.Range.Position, b.Range.Position)
	})
	comments := []wireComment{}
	for _, comment := range r.Comments {
		item := wireComment{ID: comment.ID, Resolved: comment.Resolved, Ranges: []wireRange{}}
		if comment.Length > 0 && comment.Position >= 0 && comment.Position+comment.Length <= len(visible) {
			start := positionAt(comment.Position, true)
			end := positionAt(comment.Position+comment.Length, false)
			item.Ranges = append(item.Ranges, wireRange{Position: start, Length: end - start})
		}
		comments = append(comments, item)
	}
	result := map[string]any{"content": string(utf16.Decode(expanded))}
	if len(changes) > 0 {
		result["trackedChanges"] = changes
	}
	if len(comments) > 0 {
		result["comments"] = comments
	}
	return result
}

func wireChange(mark TrackedChange, kind string, position, size int) wireTrackedChange {
	var author *string
	if mark.Metadata.Author != "" {
		author = &mark.Metadata.Author
	}
	return wireTrackedChange{
		Range:    wireRange{Position: position, Length: size},
		Tracking: wireTracking{Kind: kind, UserID: author, At: mark.Metadata.At.UTC().Format(time.RFC3339Nano)},
	}
}
