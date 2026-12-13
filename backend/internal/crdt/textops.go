package crdt

import (
	"errors"
	"slices"
	"unicode/utf16"

	"github.com/Deln0r/ygo"
)

// Operation changes text at a UTF-16 position in the document remaining after
// the preceding operation has run. Deleted text is included for validation.
type Operation struct {
	Position int     `json:"p"`
	Insert   *string `json:"i,omitempty"`
	Delete   *string `json:"d,omitempty"`
}

var ErrInvalidChange = errors.New("edit does not match the document")

// Apply checks the complete batch before mutating the CRDT. Both the browser
// replica and the legacy editor socket use the same offset and text rules.
func Apply(txn *ygo.TransactionMut, text *ygo.Text, operations []Operation) error {
	units := utf16.Encode([]rune(text.String()))
	for _, op := range operations {
		if (op.Insert == nil) == (op.Delete == nil) || op.Position < 0 ||
			op.Position > len(units) || !utf16Boundary(units, op.Position) {
			return ErrInvalidChange
		}
		if op.Insert != nil {
			if *op.Insert == "" {
				return ErrInvalidChange
			}
			units = slices.Insert(units, op.Position, utf16.Encode([]rune(*op.Insert))...)
			continue
		}
		if *op.Delete == "" {
			return ErrInvalidChange
		}
		removed := utf16.Encode([]rune(*op.Delete))
		end := op.Position + len(removed)
		if end > len(units) || !utf16Boundary(units, end) || !slices.Equal(units[op.Position:end], removed) {
			return ErrInvalidChange
		}
		units = slices.Delete(units, op.Position, end)
	}

	for _, op := range operations {
		pos := uint64(op.Position)
		if op.Insert != nil {
			if err := text.Insert(txn, pos, *op.Insert); err != nil {
				return err
			}
		} else if err := text.Delete(txn, pos, uint64(len(utf16.Encode([]rune(*op.Delete))))); err != nil {
			return err
		}
	}
	return nil
}

func utf16Boundary(units []uint16, position int) bool {
	return position == len(units) || units[position] < 0xdc00 || units[position] > 0xdfff
}

// FromDelta converts a CRDT observer delta into mutations of the previous
// editor document, preserving the portions that were untouched.
func FromDelta(before []uint16, delta []ygo.DeltaOp) []Operation {
	operations := make([]Operation, 0, len(delta))
	var previous, current int
	for _, op := range delta {
		if op.Insert != "" {
			inserted := op.Insert
			operations = append(operations, Operation{Position: current, Insert: &inserted})
			current += len(utf16.Encode([]rune(inserted)))
		}
		if op.Delete != 0 {
			end := previous + int(op.Delete)
			deleted := string(utf16.Decode(before[previous:end]))
			operations = append(operations, Operation{Position: current, Delete: &deleted})
			previous = end
		}
		previous += int(op.Retain)
		current += int(op.Retain)
	}
	return operations
}

// Replacement represents an arbitrary CRDT change to legacy clients as a
// single contiguous replacement, without splitting Unicode code points.
func Replacement(before, after string) []Operation {
	left, right := []rune(before), []rune(after)
	prefix := 0
	for prefix < min(len(left), len(right)) && left[prefix] == right[prefix] {
		prefix++
	}
	position := len(utf16.Encode(left[:prefix]))
	left, right = left[prefix:], right[prefix:]
	suffix := 0
	for suffix < min(len(left), len(right)) && left[len(left)-1-suffix] == right[len(right)-1-suffix] {
		suffix++
	}
	left, right = left[:len(left)-suffix], right[:len(right)-suffix]
	operations := make([]Operation, 0, 2)
	if len(left) != 0 {
		deleted := string(left)
		operations = append(operations, Operation{Position: position, Delete: &deleted})
	}
	if len(right) != 0 {
		inserted := string(right)
		operations = append(operations, Operation{Position: position, Insert: &inserted})
	}
	return operations
}
