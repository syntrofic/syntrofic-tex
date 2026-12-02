package editor

import (
	"fmt"
	"unicode/utf16"

	"github.com/Deln0r/ygo"
)

// Change is a CodeMirror replacement measured in UTF-16 offsets.
type Change struct {
	From   int
	To     int
	Insert string
}

// Apply applies one editor transaction. Changes refer to the same starting
// document and must be ordered and non-overlapping.
func Apply(txn *ygo.TransactionMut, text *ygo.Text, changes []Change) error {
	units := utf16.Encode([]rune(text.String()))
	last := 0
	for _, change := range changes {
		if change.From < last || change.To < change.From || change.To > len(units) {
			return fmt.Errorf("invalid editor range %d..%d", change.From, change.To)
		}
		if !boundary(units, change.From) || !boundary(units, change.To) {
			return fmt.Errorf("editor range %d..%d splits a Unicode character", change.From, change.To)
		}
		last = change.To
	}

	for i := len(changes) - 1; i >= 0; i-- {
		change := changes[i]
		if change.To != change.From {
			if err := text.Delete(txn, uint64(change.From), uint64(change.To-change.From)); err != nil {
				return err
			}
		}
		if change.Insert != "" {
			if err := text.Insert(txn, uint64(change.From), change.Insert); err != nil {
				return err
			}
		}
	}
	return nil
}

func boundary(units []uint16, index int) bool {
	return index == 0 || index == len(units) || units[index] < 0xdc00 || units[index] > 0xdfff
}

// Changes translates a ygo plain-text observer delta into CodeMirror ranges
// in the document before the update. Adjacent insert/delete parts of one
// replacement are sent as a single change.
func Changes(delta []ygo.DeltaOp) []Change {
	var changes []Change
	var offset int
	for _, op := range delta {
		if op.Retain != 0 {
			offset += int(op.Retain)
			continue
		}
		if op.Insert == "" && op.Delete == 0 {
			continue
		}
		n := len(changes)
		if n == 0 || changes[n-1].To != offset {
			changes = append(changes, Change{From: offset, To: offset})
			n++
		}
		changes[n-1].Insert += op.Insert
		offset += int(op.Delete)
		changes[n-1].To = offset
	}
	return changes
}
