package editor

import (
	"reflect"
	"testing"

	"github.com/Deln0r/ygo"
)

func TestApplyUTF16Replacements(t *testing.T) {
	doc := ygo.NewDoc()
	text := ygo.NewText(doc, "latex")
	txn := doc.WriteTxn()
	if err := text.Insert(txn, 0, "中😀文 CJK"); err != nil {
		t.Fatal(err)
	}
	txn.Commit()

	txn = doc.WriteTxn()
	err := Apply(txn, text, []Change{{From: 1, To: 2, Insert: "🚀"}})
	if err == nil || text.String() != "中😀文 CJK" {
		t.Errorf("surrogate split changed the document: %q, error %v", text.String(), err)
	}
	txn.Commit()

	txn = doc.WriteTxn()
	err = Apply(txn, text, []Change{{From: 1, To: 3, Insert: "🚀"}, {From: 5, To: 8, Insert: "LaTeX"}})
	if err != nil || text.String() != "中🚀文 LaTeX" {
		t.Errorf("UTF-16 replacements produced %q, error %v", text.String(), err)
	}
	txn.Commit()
}

func TestChangesCombineRemoteReplacement(t *testing.T) {
	delta := []ygo.DeltaOp{{Retain: 1}, {Delete: 2}, {Insert: "🚀"}, {Retain: 1}, {Insert: "乙"}}
	want := []Change{{From: 1, To: 3, Insert: "🚀"}, {From: 4, To: 4, Insert: "乙"}}
	if got := Changes(delta); !reflect.DeepEqual(got, want) {
		t.Fatalf("remote edit = %#v, want %#v", got, want)
	}
}
