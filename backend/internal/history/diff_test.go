package history

import (
	"testing"

	"github.com/sergi/go-diff/diffmatchpatch"
)

func TestCombinedTextDiffPreservesAuthorship(t *testing.T) {
	parts := []textPart{{content: []rune("原🧪验"), kind: diffmatchpatch.DiffEqual}}
	parts = applyTextDiff(parts, computeEdit("原🧪验", "原🧪后添验"), changeMeta{Users: []*user{{ID: "first"}}})
	parts = applyTextDiff(parts, computeEdit("原🧪后添验", "原后添尾"), changeMeta{Users: []*user{{ID: "second"}}})
	insertions := make(map[string]string)
	deletions := make(map[string]string)
	var current string
	for _, part := range parts {
		switch part.kind {
		case diffmatchpatch.DiffEqual:
			current += string(part.content)
		case diffmatchpatch.DiffInsert:
			current += string(part.content)
			insertions[part.meta.Users[0].ID] += string(part.content)
		case diffmatchpatch.DiffDelete:
			deletions[part.meta.Users[0].ID] += string(part.content)
		}
	}
	if current != "原后添尾" || insertions["first"] != "后添" || insertions["second"] != "尾" || deletions["second"] != "🧪验" {
		t.Fatalf("incorrect reconstruction %q, insertions %v, deletions %v", current, insertions, deletions)
	}
}
