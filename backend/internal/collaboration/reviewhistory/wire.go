package reviewhistory

import (
	"cmp"
	"slices"
	"time"
	"unicode/utf16"

	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/tracked"
)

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
// are part of its underlying snapshot text, but its editor and ZIP readers
// filter those ranges out.
func (r Ranges) RawDocument(body string) map[string]any {
	if r.Empty() {
		return map[string]any{"content": body}
	}
	visible := utf16.Encode([]rune(body))
	var ghosts []tracked.Change
	for _, mark := range r.Changes {
		if mark.Op.Delete != nil && mark.Op.Position >= 0 && mark.Op.Position <= len(visible) {
			ghosts = append(ghosts, mark)
		}
	}
	slices.SortStableFunc(ghosts, func(a, b tracked.Change) int {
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

func wireChange(mark tracked.Change, kind string, position, size int) wireTrackedChange {
	var author *string
	if mark.Metadata.Author != "" {
		author = &mark.Metadata.Author
	}
	return wireTrackedChange{Range: wireRange{Position: position, Length: size},
		Tracking: wireTracking{Kind: kind, UserID: author, At: mark.Metadata.At.UTC().Format(time.RFC3339Nano)}}
}
