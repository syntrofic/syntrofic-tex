package tracked

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"slices"
	"time"
	"unicode/utf16"

	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/textops"
)

type Metadata struct {
	Author string    `json:"user_id"`
	At     time.Time `json:"ts"`
}

type Change struct {
	ID       string            `json:"id"`
	Op       textops.Operation `json:"op"`
	Metadata Metadata          `json:"metadata"`
}

// Advance transforms pending changes through the merged CRDT's exact edits.
// Positions use UTF-16 and each edit is relative to the previous one.
func Advance(changes []Change, edits []textops.Operation, author string, at time.Time, track, undo bool) []Change {
	metadata := Metadata{Author: author, At: at.UTC()}
	for _, edit := range edits {
		switch {
		case edit.Insert != nil && *edit.Insert != "":
			changes = advanceInsert(changes, edit.Position, *edit.Insert, metadata, track, undo)
		case edit.Delete != nil && *edit.Delete != "":
			changes = advanceDelete(changes, edit.Position, *edit.Delete, metadata, track)
		}
	}
	return changes
}

func advanceInsert(changes []Change, position int, insertion string, meta Metadata, track, undo bool) []Change {
	length := units(insertion)
	next := make([]Change, 0, len(changes)+2)
	pending := insertion
	restored := false
	for _, change := range changes {
		start, op := change.Op.Position, change.Op
		switch {
		case op.Delete != nil:
			if !restored && undo && position == start && samePrefix(*op.Delete, insertion) {
				// Undoing a deletion restores its original characters and
				// cancels only the corresponding prefix of the suggestion.
				update := utf16.Encode([]rune(*op.Delete))
				if len(update) > length {
					change.Op.Delete = textAt(update[length:])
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
			end := start + units(*op.Insert)
			switch {
			case position <= start:
				change.Op.Position += length
				next = append(next, change)
			case position < end:
				encoded := utf16.Encode([]rune(*op.Insert))
				left := position - start
				change.Op.Insert = textAt(encoded[:left])
				next = append(next, change)
				right := change
				right.ID = newID()
				right.Op.Insert = textAt(encoded[left:])
				right.Op.Position = position + length
				next = append(next, right)
			default:
				next = append(next, change)
			}
		}
	}
	if track && pending != "" {
		next = append(next, Change{ID: newID(), Op: textops.Operation{Position: position, Insert: &pending}, Metadata: meta})
	}
	return sortAndMerge(next)
}

func advanceDelete(changes []Change, position int, removed string, meta Metadata, track bool) []Change {
	deleted := utf16.Encode([]rune(removed))
	end := position + len(deleted)
	next := make([]Change, 0, len(changes)+1)
	var canceled []span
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
			canceled = append(canceled, span{from - position, to - position})
			content = append(content[:from-start], content[to-start:]...)
			if len(content) == 0 {
				continue
			}
			change.Op.Insert = textAt(content)
			change.Op.Position = min(start, position)
		}
		next = append(next, change)
	}
	if track {
		from := 0
		for _, overlap := range overlaps {
			next = appendNewDeletion(next, position, withoutSpans(deleted, canceled, from, overlap.offset), meta)
			next = append(next, overlap.change)
			from = overlap.offset
		}
		next = appendNewDeletion(next, position, withoutSpans(deleted, canceled, from, len(deleted)), meta)
	}
	return sortAndMerge(next)
}

type span struct{ from, to int }

type overlappingDelete struct {
	offset int
	change Change
}

func withoutSpans(content []uint16, canceled []span, from, to int) []uint16 {
	var retained []uint16
	for _, canceled := range canceled {
		if canceled.to <= from || canceled.from >= to {
			continue
		}
		if canceled.from > from {
			retained = append(retained, content[from:canceled.from]...)
		}
		from = min(to, canceled.to)
	}
	return append(retained, content[from:to]...)
}

func appendNewDeletion(changes []Change, position int, content []uint16, meta Metadata) []Change {
	if len(content) == 0 {
		return changes
	}
	return append(changes, Change{ID: newID(), Op: textops.Operation{Position: position, Delete: textAt(content)}, Metadata: meta})
}

func sortAndMerge(changes []Change) []Change {
	slices.SortStableFunc(changes, func(a, b Change) int {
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
				case last.Op.Insert != nil && change.Op.Insert != nil && last.Op.Position+units(*last.Op.Insert) == change.Op.Position:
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

func samePrefix(text, prefix string) bool {
	return len(text) >= len(prefix) && text[:len(prefix)] == prefix
}

func textAt(encoded []uint16) *string {
	value := string(utf16.Decode(encoded))
	return &value
}

func units(value string) int {
	length := 0
	for _, char := range value {
		length++
		if char > 0xffff {
			length++
		}
	}
	return length
}

func newID() string {
	var value [12]byte
	rand.Read(value[:])
	return hex.EncodeToString(value[:])
}
