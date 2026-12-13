package collab

import (
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/crdt"
)

func TestTrackedChangesPreserveAuthorsThroughOverlappingEdits(t *testing.T) {
	at := time.Unix(1, 0)
	insert := func(p int, content string) crdt.Operation { return crdt.Operation{Position: p, Insert: &content} }
	remove := func(p int, content string) crdt.Operation { return crdt.Operation{Position: p, Delete: &content} }
	first := AdvanceTrackedChanges(nil, []crdt.Operation{insert(2, "甲🧪乙")}, "first", at, true, false)
	next := AdvanceTrackedChanges(first, []crdt.Operation{insert(5, "中")}, "second", at, true, false)
	if len(next) != 3 || *next[0].Op.Insert != "甲🧪" || *next[1].Op.Insert != "中" || *next[2].Op.Insert != "乙" ||
		next[2].Op.Position != 6 || next[0].Metadata.Author != "first" || next[1].Metadata.Author != "second" {
		t.Fatalf("insertion split mismatch: %+v", next)
	}
	changed := AdvanceTrackedChanges(next, []crdt.Operation{remove(3, "🧪")}, "second", at, true, false)
	if len(changed) != 3 || *changed[0].Op.Insert != "甲" || changed[1].Op.Position != 3 || changed[0].Op.Delete != nil {
		t.Fatalf("deletion should cancel the pending insertion: %+v", changed)
	}
}

func TestBackspaceMarksAndUndoPreserveDeletionOrder(t *testing.T) {
	at := time.Unix(1, 0)
	a, b := "甲", "乙"
	changes := AdvanceTrackedChanges(nil, []crdt.Operation{{Position: 4, Delete: &b}, {Position: 3, Delete: &a}},
		"reviewer", at, true, false)
	if len(changes) != 1 || changes[0].Op.Position != 3 || *changes[0].Op.Delete != "甲乙" {
		t.Fatalf("backspace order changed: %+v", changes)
	}
	changes = AdvanceTrackedChanges(changes, []crdt.Operation{{Position: 3, Insert: &a}}, "reviewer", at, true, true)
	if len(changes) != 1 || changes[0].Op.Position != 4 || *changes[0].Op.Delete != b {
		t.Fatalf("partial undo did not remove just the restored text: %+v", changes)
	}
}
