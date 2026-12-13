package legacyimport

import (
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestApplyCommentSortsMultiSpanRangesWithoutPanic(t *testing.T) {
	file := replayFile{
		entry: entry{
			ID:   "0123456789abcdef01234567",
			Kind: "doc",
			Name: "main.tex",
			Body: "Hello world from legacy history comments!",
		},
		Comments: map[string]historyComment{},
	}
	ranges := []historySpan{
		{Pos: 12, Length: 4},
		{Pos: 0, Length: 5},
	}
	if err := file.applyComment(historyEdit{
		Comment: "0123456789abcdef01234567",
		Ranges:  &ranges,
	}); err != nil {
		t.Fatalf("applyComment failed: %v", err)
	}
	entry, err := file.editorEntry()
	if err != nil {
		t.Fatalf("editorEntry failed: %v", err)
	}
	if len(entry.Ranges.Comments) != 1 || entry.Ranges.Comments[0].Op.Position != 0 {
		t.Fatalf("unexpected normalized comment range: %+v", entry.Ranges.Comments)
	}
}

func TestReadFeaturesImportsAllExtendedOverrides(t *testing.T) {
	raw, err := bson.Marshal(bson.M{
		"compileTimeout": int32(300),
		"collaborators":  int32(4),
		"versioning":     false,
		"trackChanges":   false,
		"symbolPalette":  false,
		"gitBridge":      false,
		"dropbox":        false,
		"github":         false,
		"gitlab":         false,
		"gitea":          false,
		"zotero":         false,
		"mendeley":       false,
	})
	if err != nil {
		t.Fatal(err)
	}
	var got accountfeatures.Overrides
	readFeatures(raw, &got)
	if got.Count() != 12 || *got.CompileTimeout != 300 || *got.Collaborators != 4 || *got.Dropbox || *got.GitBridge {
		t.Fatalf("readFeatures did not read all 12 override fields: %+v (count=%d)", got, got.Count())
	}
}
