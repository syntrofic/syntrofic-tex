package history

import (
	"strings"
	"testing"
)

func TestUnifiedDiffPreservesContextAndFinalLineBreak(t *testing.T) {
	for _, item := range []struct {
		name    string
		changes []docChange
		want    string
	}{
		{
			name:    "ordinary text change",
			changes: []docChange{{Delete: "First"}, {Insert: "Second"}, {Unchanged: " version\nUnchanged line"}},
			want:    "@@ -1,2 +1,2 @@\n-First version\n+Second version\n Unchanged line\n\\ No newline at end of file",
		},
		{
			name:    "final line break added",
			changes: []docChange{{Unchanged: "Last line"}, {Insert: "\n"}},
			want:    "@@ -1,1 +1,1 @@\n-Last line\n\\ No newline at end of file\n+Last line",
		},
		{
			name:    "identical",
			changes: []docChange{{Unchanged: "文档\n"}},
		},
	} {
		t.Run(item.name, func(t *testing.T) {
			patch := unifiedDiff("history.tex", item.changes)
			if item.want == "" {
				if patch != "" {
					t.Fatalf("unchanged document diff = %q", patch)
				}
				return
			}
			if !strings.HasPrefix(patch, "--- a/history.tex\n+++ b/history.tex\n") || !strings.Contains(patch, item.want) {
				t.Fatalf("diff = %q, missing %q", patch, item.want)
			}
		})
	}
}
