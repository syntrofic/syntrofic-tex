//go:build js && wasm

package main

import (
	"context"
	"fmt"
	"syscall/js"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/client"
	"github.com/syntrofic/syntrofic-tex/prototypes/collaboration/internal/editor"
)

const editorOrigin = "codemirror"

func main() {
	js.Global().Set("startCollaboration", js.FuncOf(startCollaboration))
	select {}
}

func startCollaboration(_ js.Value, args []js.Value) any {
	baseURL, room := args[0].String(), args[1].String()
	renderChanges, renderStatus := args[2], args[3]

	peer, err := client.New(client.Options{
		URL:      baseURL,
		DocName:  room,
		OnSynced: func(synced bool) { renderStatus.Invoke(synced) },
	})
	if err != nil {
		return err.Error()
	}
	doc := peer.Doc()
	text := ygo.NewText(doc, "latex")
	undo := ygo.NewUndoManagerWithOptions(doc, ygo.UndoManagerOptions{
		TrackedOrigins: map[any]struct{}{editorOrigin: {}},
	}, text)

	// This buffer is touched only by observers under the document's write
	// lock. Text observers run before the transaction observer and supply
	// the delta, while the transaction supplies its origin.
	var pending []editor.Change
	text.Observe(func(event *ygo.TextEvent) { pending = editor.Changes(event.Delta) })
	doc.OnAfterTransaction(func(txn *ygo.TransactionMut) {
		if txn.Origin != editorOrigin && len(pending) != 0 {
			patch := make([]any, len(pending))
			for i, change := range pending {
				patch[i] = map[string]any{
					"from": change.From, "to": change.To, "insert": change.Insert,
				}
			}
			renderChanges.Invoke(patch)
		}
		pending = nil
	})

	apply := js.FuncOf(func(_ js.Value, args []js.Value) any {
		changes := make([]editor.Change, args[0].Length())
		for i := range changes {
			change := args[0].Index(i)
			changes[i] = editor.Change{
				From: change.Get("from").Int(), To: change.Get("to").Int(),
				Insert: change.Get("insert").String(),
			}
		}
		txn := doc.WriteTxn()
		txn.Origin = editorOrigin
		defer txn.Commit()
		if err := editor.Apply(txn, text, changes); err != nil {
			return err.Error()
		}
		return nil
	})

	if err := peer.Connect(context.Background()); err != nil {
		apply.Release()
		return fmt.Sprintf("start ygo: %v", err)
	}

	// The fixture uses one Go sync session for the lifetime of the page.
	return map[string]any{
		"apply": apply,
		"undo":  js.FuncOf(func(_ js.Value, _ []js.Value) any { return undo.Undo() }),
		"redo":  js.FuncOf(func(_ js.Value, _ []js.Value) any { return undo.Redo() }),
	}
}
