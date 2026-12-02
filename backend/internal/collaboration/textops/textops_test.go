package textops

import (
	"errors"
	"testing"
	"unicode/utf16"

	"github.com/Deln0r/ygo"
)

func TestUTF16EditsAndRemotePatches(t *testing.T) {
	doc := ygo.NewDoc()
	text := ygo.NewText(doc, "latex")
	apply := func(ops []Operation) error {
		txn := doc.WriteTxn()
		defer txn.Commit()
		return Apply(txn, text, ops)
	}

	seed := "源🧪稿"
	if err := apply([]Operation{{Insert: &seed}}); err != nil {
		t.Fatal(err)
	}
	input := "新"
	rejected := []Operation{{Position: 0, Insert: &input}, {Position: 3, Insert: &input}}
	if err := apply(rejected); !errors.Is(err, ErrInvalidChange) || text.String() != seed {
		t.Fatalf("invalid batch changed %q: %v", text.String(), err)
	}

	replacement := "源💻稿"
	observed := make([]Operation, 0, 2)
	text.Observe(func(event *ygo.TextEvent) {
		observed = FromDelta(utf16.Encode([]rune(seed)), event.Delta)
	})
	if err := apply(Replacement(seed, replacement)); err != nil {
		t.Fatal(err)
	}
	if text.String() != replacement {
		t.Fatalf("expected %q, got %q", replacement, text.String())
	}
	if len(observed) != 2 || observed[0].Position != 1 || observed[0].Delete == nil ||
		*observed[0].Delete != "🧪" || observed[1].Position != 1 ||
		observed[1].Insert == nil || *observed[1].Insert != "💻" {
		t.Fatalf("invalid remote replacement: %#v", observed)
	}
}
