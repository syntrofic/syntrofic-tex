package crdt

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/Deln0r/ygo"
)

func TestCreateAndResolveAcrossConcurrentEdits(t *testing.T) {
	doc := ygo.NewDoc()
	text := ygo.NewText(doc, "latex")
	txn := doc.WriteTxn()
	if err := text.Insert(txn, 0, "前文🧪选区内容🚀后文"); err != nil {
		t.Fatal(err)
	}
	txn.Commit()

	// "前文🧪" = 2 + 2 = 4 UTF-16 units; "选区内容" = 4 UTF-16 units -> [4, 8)
	r, err := CreateRange(text, 4, 8)
	if err != nil {
		t.Fatalf("CreateRange valid range: %v", err)
	}

	pos, selected, err := r.Resolve(doc, text)
	if err != nil || pos != 4 || selected != "选区内容" {
		t.Fatalf("initial Resolve = (%d, %q, %v)", pos, selected, err)
	}

	// Insertions at the outer boundaries stay outside the selection.
	txn = doc.WriteTxn()
	if err := text.Insert(txn, 4, "左"); err != nil {
		t.Fatal(err)
	}
	if err := text.Insert(txn, 9, "右"); err != nil {
		t.Fatal(err)
	}
	txn.Commit()

	pos, selected, err = r.Resolve(doc, text)
	if err != nil || pos != 5 || selected != "选区内容" {
		t.Fatalf("outer-boundary Resolve = (%d, %q, %v)", pos, selected, err)
	}

	// Insertion strictly inside the selection expands the anchored text.
	txn = doc.WriteTxn()
	if err := text.Insert(txn, 7, "✨"); err != nil {
		t.Fatal(err)
	}
	txn.Commit()

	pos, selected, err = r.Resolve(doc, text)
	if err != nil || pos != 5 || selected != "选区✨内容" {
		t.Fatalf("inner-insert Resolve = (%d, %q, %v)", pos, selected, err)
	}

	// Deleting the entire anchored span collapses cleanly to a zero-length point.
	txn = doc.WriteTxn()
	if err := text.Delete(txn, 5, 5); err != nil {
		t.Fatal(err)
	}
	txn.Commit()

	pos, selected, err = r.Resolve(doc, text)
	if err != nil || pos != 5 || selected != "" {
		t.Fatalf("collapsed Resolve = (%d, %q, %v)", pos, selected, err)
	}
}

func TestCreatePointAndValidationErrors(t *testing.T) {
	doc := ygo.NewDoc()
	text := ygo.NewText(doc, "latex")
	txn := doc.WriteTxn()
	if err := text.Insert(txn, 0, "ab🧪cd"); err != nil {
		t.Fatal(err)
	}
	txn.Commit()

	if _, err := CreateRange(text, -1, 2); !errors.Is(err, ErrRange) {
		t.Fatalf("negative start = %v", err)
	}
	if _, err := CreateRange(text, 2, 2); !errors.Is(err, ErrRange) {
		t.Fatalf("empty range = %v", err)
	}
	if _, err := CreateRange(text, 3, 2); !errors.Is(err, ErrRange) {
		t.Fatalf("reversed range = %v", err)
	}
	if _, err := CreateRange(text, 0, 7); !errors.Is(err, ErrRange) {
		t.Fatalf("past-end range = %v", err)
	}

	if _, err := CreatePoint(text, -1); !errors.Is(err, ErrRange) {
		t.Fatalf("negative point = %v", err)
	}
	if _, err := CreatePoint(text, 7); !errors.Is(err, ErrRange) {
		t.Fatalf("past-end point = %v", err)
	}

	pt, err := CreatePoint(text, 4)
	if err != nil {
		t.Fatalf("CreatePoint: %v", err)
	}
	pos, selected, err := pt.Resolve(doc, text)
	if err != nil || pos != 4 || selected != "" {
		t.Fatalf("point Resolve = (%d, %q, %v)", pos, selected, err)
	}

	// Mid-surrogate anchor (index 3 is the low surrogate of "🧪" at [2,4)) must fail Resolve.
	midSurrogate, err := CreatePoint(text, 3)
	if err != nil {
		t.Fatalf("CreatePoint mid-surrogate: %v", err)
	}
	if _, _, err := midSurrogate.Resolve(doc, text); !errors.Is(err, ErrRange) {
		t.Fatalf("expected ErrRange on low-surrogate boundary, got %v", err)
	}

	// Malformed / oversized / cross-branch anchors must fail Resolve with ErrRange.
	for _, bad := range []Range{
		{Start: "", End: pt.End},
		{Start: strings.Repeat("A", maxEncodedPosition+4), End: pt.End},
		{Start: "not-base64!!!", End: pt.End},
		{Start: base64.StdEncoding.EncodeToString([]byte{0xff, 0xff, 0xff}), End: pt.End},
	} {
		if _, _, err := bad.Resolve(doc, text); !errors.Is(err, ErrRange) {
			t.Fatalf("bad anchor %+v returned %v, want ErrRange", bad, err)
		}
	}

	other := ygo.NewText(doc, "other")
	txn = doc.WriteTxn()
	_ = other.Insert(txn, 0, "hello")
	txn.Commit()
	otherRange, err := CreateRange(other, 0, 3)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := otherRange.Resolve(doc, text); !errors.Is(err, ErrRange) {
		t.Fatalf("cross-branch anchor returned %v, want ErrRange", err)
	}
}
