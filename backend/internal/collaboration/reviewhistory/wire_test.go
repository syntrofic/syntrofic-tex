package reviewhistory

import (
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/textops"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/tracked"
)

func TestRawReviewSnapshotPreservesGhostAndUTF16Offsets(t *testing.T) {
	before, after, insertion := "前", "后", "🧪b"
	meta := tracked.Metadata{Author: "0123456789abcdef01234567", At: time.Unix(1, 0)}
	state := Ranges{
		Comments: []Comment{{ID: "comment", Position: 1, Length: 3, Resolved: true}},
		Changes: []tracked.Change{
			{Op: textops.Operation{Position: 1, Delete: &before}, Metadata: meta},
			{Op: textops.Operation{Position: 1, Insert: &insertion}, Metadata: meta},
			{Op: textops.Operation{Position: 3, Delete: &after}, Metadata: meta},
		},
	}
	payload := state.RawDocument("a🧪b")
	if payload["content"] != "a前🧪后b" {
		t.Fatalf("wrong raw document: %+v", payload)
	}
	marks := payload["trackedChanges"].([]wireTrackedChange)
	expected := []wireRange{{1, 1}, {2, 2}, {4, 1}, {5, 1}}
	if len(marks) != len(expected) {
		t.Fatalf("expected both ghosts and two separate visible insertion segments: %+v", marks)
	}
	for i, mark := range marks {
		if mark.Range != expected[i] {
			t.Fatalf("wrong UTF-16 range %d: %+v", i, mark)
		}
	}
	comment := payload["comments"].([]wireComment)[0]
	if !comment.Resolved || comment.Ranges[0] != (wireRange{2, 4}) {
		t.Fatalf("comment should span the visible text and internal ghost: %+v", comment)
	}
}
