package integrations

import (
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/gitbridge"
)

func TestMergeTreeAndReplayProjectEdits(t *testing.T) {
	base := []gitbridge.File{
		{Path: "main.tex", Content: []byte("line1\nline2\nline3\n")},
		{Path: "remove-me.tex", Content: []byte("old")},
	}
	project := []gitbridge.File{
		{Path: "main.tex", Content: []byte("line1-local\nline2\nline3\n")},
		{Path: "added-local.tex", Content: []byte("local")},
	}
	remote := []gitbridge.File{
		{Path: "main.tex", Content: []byte("line1\nline2\nline3-remote\n")},
		{Path: "remove-me.tex", Content: []byte("old")},
		{Path: "added-remote.tex", Content: []byte("remote")},
	}

	merged, clean := MergeTree(base, project, remote)
	if !clean || len(merged) != 3 {
		t.Fatalf("expected clean 3-way merge, got clean=%v files=%+v", clean, merged)
	}
	gotMap := fileMap(merged)
	if string(gotMap["main.tex"].data) != "line1-local\nline2\nline3-remote\n" ||
		!gotMap["added-local.tex"].present || !gotMap["added-remote.tex"].present || gotMap["remove-me.tex"].present {
		t.Fatalf("unexpected merged contents: %+v", gotMap)
	}

	// Overlapping edits on the same line must report a conflict.
	conflictRemote := []gitbridge.File{
		{Path: "main.tex", Content: []byte("line1-conflicting\nline2\nline3\n")},
	}
	if _, clean := MergeTree(base[:1], project[:1], conflictRemote); clean {
		t.Fatal("expected overlapping line edit to report conflict")
	}

	// File vs folder path collision between local and remote must report a conflict.
	if _, clean := MergeTree(nil,
		[]gitbridge.File{{Path: "docs", Content: []byte("file")}},
		[]gitbridge.File{{Path: "docs/sub.tex", Content: []byte("nested")}},
	); clean {
		t.Fatal("expected file-vs-directory collision to report conflict")
	}

	replayed := ReplayProjectEdits(base, project, conflictRemote)
	replayedMap := fileMap(replayed)
	if string(replayedMap["main.tex"].data) != "line1-local\nline2\nline3\n" ||
		!replayedMap["added-local.tex"].present || replayedMap["remove-me.tex"].present {
		t.Fatalf("unexpected ReplayProjectEdits result: %+v", replayedMap)
	}
}
