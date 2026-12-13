//go:build js && wasm

package main

import (
	"encoding/base64"
	"syscall/js"
	"unicode/utf16"

	"github.com/Deln0r/ygo"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/anchors"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/textops"
)

const localEdit = "editor"

func main() {
	js.Global().Set("newSyntroficTextDocument", js.FuncOf(newDocument))
	js.Global().Set("mergeSyntroficTextUpdates", js.FuncOf(mergeUpdates))
	select {}
}

func mergeUpdates(_ js.Value, args []js.Value) any {
	if len(args) < 1 || args[0].Type() != js.TypeObject {
		return "invalid updates array"
	}
	lengthVal := args[0].Get("length")
	if lengthVal.Type() != js.TypeNumber || lengthVal.Int() < 0 {
		return "invalid updates array"
	}
	updates := make([][]byte, lengthVal.Int())
	for i := range updates {
		item := args[0].Index(i)
		if item.Type() != js.TypeString {
			return "invalid update element"
		}
		var err error
		updates[i], err = base64.StdEncoding.DecodeString(item.String())
		if err != nil {
			return err.Error()
		}
	}
	merged, err := ygo.MergeUpdates(updates)
	if err != nil {
		return err.Error()
	}
	return map[string]any{"update": base64.StdEncoding.EncodeToString(merged)}
}

func newDocument(_ js.Value, args []js.Value) any {
	if len(args) < 1 || args[0].Type() != js.TypeString {
		return "invalid initial document state"
	}
	doc := ygo.NewDoc()
	value := ygo.NewText(doc, "latex")
	if err := applyUpdate(doc, args[0].String()); err != nil {
		return err.Error()
	}
	var update []byte
	var delta []ygo.DeltaOp
	doc.OnUpdate(func(encoded []byte, origin any) {
		if origin == localEdit {
			update = append([]byte(nil), encoded...)
		}
	})
	value.Observe(func(event *ygo.TextEvent) { delta = event.Delta })

	text := js.FuncOf(func(_ js.Value, _ []js.Value) any { return value.String() })
	edit := js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 {
			return "invalid operations"
		}
		operations, ok := readOperations(args[0])
		if !ok {
			return "invalid operations"
		}
		update = nil
		txn := doc.WriteTxn()
		txn.Origin = localEdit
		err := textops.Apply(txn, value, operations)
		txn.Commit()
		if err != nil {
			return err.Error()
		}
		return map[string]any{"update": base64.StdEncoding.EncodeToString(update)}
	})
	merge := js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 || args[0].Type() != js.TypeString {
			return "invalid document update"
		}
		before := utf16.Encode([]rune(value.String()))
		delta = nil
		if err := applyUpdate(doc, args[0].String()); err != nil {
			return err.Error()
		}
		ops := textops.FromDelta(before, delta)
		operations := make([]any, len(ops))
		for i, op := range ops {
			if op.Insert != nil {
				operations[i] = map[string]any{"p": op.Position, "i": *op.Insert}
			} else {
				operations[i] = map[string]any{"p": op.Position, "d": *op.Delete}
			}
		}
		return operations
	})
	makeAnchor := js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 2 || args[0].Type() != js.TypeNumber || args[1].Type() != js.TypeNumber {
			return anchors.ErrRange.Error()
		}
		anchor, err := anchors.Create(value, args[0].Int(), args[1].Int())
		if err != nil {
			return err.Error()
		}
		return map[string]any{"start": anchor.Start, "end": anchor.End}
	})
	resolveAnchor := js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 2 || args[0].Type() != js.TypeString || args[1].Type() != js.TypeString {
			return nil
		}
		anchor := anchors.Range{Start: args[0].String(), End: args[1].String()}
		position, text, err := anchor.Resolve(doc, value)
		if err != nil {
			return nil
		}
		return map[string]any{"position": position, "text": text}
	})
	var closeDoc js.Func
	closeDoc = js.FuncOf(func(_ js.Value, _ []js.Value) any {
		text.Release()
		edit.Release()
		merge.Release()
		makeAnchor.Release()
		resolveAnchor.Release()
		closeDoc.Release()
		return nil
	})
	return map[string]any{"text": text, "edit": edit, "merge": merge, "close": closeDoc,
		"makeAnchor": makeAnchor, "resolveAnchor": resolveAnchor}
}

func applyUpdate(doc *ygo.Doc, encoded string) error {
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return err
	}
	return ygo.ApplyUpdate(doc, data)
}

func readOperations(values js.Value) ([]textops.Operation, bool) {
	if values.Type() != js.TypeObject {
		return nil, false
	}
	lengthVal := values.Get("length")
	if lengthVal.Type() != js.TypeNumber || lengthVal.Int() < 0 {
		return nil, false
	}
	operations := make([]textops.Operation, lengthVal.Int())
	for i := range operations {
		value := values.Index(i)
		if value.Type() != js.TypeObject {
			return nil, false
		}
		pos := value.Get("p")
		if pos.Type() != js.TypeNumber {
			return nil, false
		}
		operations[i].Position = pos.Int()
		if insert := value.Get("i"); insert.Type() == js.TypeString {
			text := insert.String()
			operations[i].Insert = &text
		}
		if remove := value.Get("d"); remove.Type() == js.TypeString {
			text := remove.String()
			operations[i].Delete = &text
		}
	}
	return operations, true
}
