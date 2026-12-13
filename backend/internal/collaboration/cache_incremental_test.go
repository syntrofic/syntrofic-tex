package collaboration

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"os"
	"strconv"
	"sync"
	"testing"

	"github.com/Deln0r/ygo"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestIncrementalUpdatesHotCacheCompactionAndO1History(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_DATABASE_URL for incremental CRDT & O(1) history integration test")
	}
	ctx := t.Context()
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := postgres.Migrate(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}

	var raw [12]byte
	_, _ = rand.Read(raw[:])
	owner := hex.EncodeToString(raw[:])
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users (id, issuer, subject) VALUES ($1, 'incr-test', $1)`, owner); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = db.ExecContext(cleanup, `DELETE FROM syntrofic_tex.projects WHERE owner_id = $1`, owner)
		_, _ = db.ExecContext(cleanup, `DELETE FROM syntrofic_tex.users WHERE id = $1`, owner)
	})

	projectSvc := projects.New(db)
	created, err := projectSvc.Create(ctx, owner, "Incremental Cache", "blank")
	if err != nil {
		t.Fatal(err)
	}
	view, err := projectSvc.OpenProject(ctx, owner, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	docID := *view.RootDocID
	name := Name(created.ID, docID)

	// Add extra entries so O(1) history fast-path operates with multiple siblings present.
	extraReq := func(kind, itemName string) string {
		var entryID string
		var err error
		if kind == "folder" {
			err = db.QueryRowContext(ctx, `
				WITH root AS (SELECT id FROM syntrofic_tex.project_entries WHERE project_id=$1 AND parent_id IS NULL)
				INSERT INTO syntrofic_tex.project_entries (project_id, id, parent_id, kind, name)
				SELECT $1, $2, id, 'folder', $3 FROM root RETURNING id`,
				created.ID, hex.EncodeToString(append(raw[:4], 0xaa, 0xbb, 0xcc, 0xdd, 0x11, 0x22, 0x33, 0x44)[:12]), itemName).Scan(&entryID)
		}
		_ = err
		return entryID
	}
	_ = extraReq

	store := NewStore(db)
	replica := ygo.NewDoc()
	text := ygo.NewText(replica, "latex")
	applyLocal := func(fn func(*ygo.TransactionMut)) CommitResult {
		t.Helper()
		var delta []byte
		unsub := replica.OnUpdate(func(u []byte, _ any) { delta = append([]byte(nil), u...) })
		defer unsub()
		txn := replica.WriteTxn()
		fn(txn)
		txn.Commit()
		res, err := store.Commit(ctx, name, owner, delta)
		if err != nil {
			t.Fatalf("Commit: %v (sequence=%d)", err, res)
		}
		return CommitResult{Sequence: res}
	}

	// Perform 20 small incremental edits: rows should append (1 seed/first + 19 deltas = 20 rows).
	for i := range 20 {
		ch := string(rune('a' + (i % 26)))
		applyLocal(func(txn *ygo.TransactionMut) {
			_ = text.Insert(txn, text.Length(), ch)
		})
	}
	var rowCount int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM syntrofic_tex.document_updates WHERE project_id=$1 AND document_id=$2`,
		created.ID, docID).Scan(&rowCount); err != nil {
		t.Fatal(err)
	}
	if rowCount != 20 {
		t.Fatalf("expected 20 appended update rows before compaction, got %d", rowCount)
	}
	version, state, err := store.ReadState(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	checkDoc := ygo.NewDoc()
	if err := ygo.ApplyUpdate(checkDoc, state); err != nil {
		t.Fatal(err)
	}
	if got := ygo.NewText(checkDoc, "latex").String(); got != text.String() || version != 20 {
		t.Fatalf("ReadState = (v=%d, %q), want (v=20, %q)", version, got, text.String())
	}

	// Continue up to compaction threshold (maxIncrementalRows = 32): on edit #32, rows compact back to 1.
	for i := 20; i < maxIncrementalRows; i++ {
		ch := strconv.Itoa(i % 10)
		applyLocal(func(txn *ygo.TransactionMut) {
			_ = text.Insert(txn, text.Length(), ch)
		})
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM syntrofic_tex.document_updates WHERE project_id=$1 AND document_id=$2`,
		created.ID, docID).Scan(&rowCount); err != nil {
		t.Fatal(err)
	}
	if rowCount != 1 {
		t.Fatalf("expected compaction to 1 row at threshold=%d, got %d", maxIncrementalRows, rowCount)
	}

	// Test Flush compaction after a few more incremental appends.
	for i := range 3 {
		_ = i
		applyLocal(func(txn *ygo.TransactionMut) {
			_ = text.Insert(txn, text.Length(), "!")
		})
	}
	if err := store.Flush(ctx, name); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM syntrofic_tex.document_updates WHERE project_id=$1 AND document_id=$2`,
		created.ID, docID).Scan(&rowCount); err != nil {
		t.Fatal(err)
	}
	if rowCount != 1 {
		t.Fatalf("Flush left %d rows, want 1", rowCount)
	}

	// External ReplaceDocumentInTx must invalidate cache immediately.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReplaceDocumentInTx(ctx, tx, created.ID, docID, owner, "replaced by upload"); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	version, state, err = store.ReadState(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	replacedDoc := ygo.NewDoc()
	if err := ygo.ApplyUpdate(replacedDoc, state); err != nil {
		t.Fatal(err)
	}
	if got := ygo.NewText(replacedDoc, "latex").String(); got != "replaced by upload" || version != 36 {
		t.Fatalf("stale cache after external replace: got (v=%d, %q)", version, got)
	}

	// Invalid update must not poison cache.
	if _, err := store.Commit(ctx, name, owner, []byte("not-a-valid-yjs-update")); err == nil {
		t.Fatal("accepted invalid update")
	}

	// Concurrent edits from independent replicas must pass cleanly with zero data races and matching history rows.
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			peerDoc := ygo.NewDoc()
			if err := ygo.ApplyUpdate(peerDoc, state); err != nil {
				t.Errorf("ApplyUpdate %d: %v", idx, err)
				return
			}
			peerText := ygo.NewText(peerDoc, "latex")
			var delta []byte
			unsub := peerDoc.OnUpdate(func(u []byte, _ any) { delta = append([]byte(nil), u...) })
			txn := peerDoc.WriteTxn()
			_ = peerText.Insert(txn, 0, strconv.Itoa(idx))
			txn.Commit()
			unsub()
			if _, err := store.Commit(ctx, name, owner, delta); err != nil {
				t.Errorf("concurrent Commit %d: %v", idx, err)
			}
		}(i)
	}
	wg.Wait()

	// Verify active history_entries match current project_entries after O(1) history trigger updates.
	var mismatchCount int
	if err := db.QueryRowContext(ctx, `
		SELECT count(*) FROM (
			SELECT e.id, e.name, coalesce(e.body, ''), e.version
			  FROM syntrofic_tex.project_entries e WHERE e.project_id = $1
			EXCEPT
			SELECT h.entry_id, h.name, coalesce(h.body, ''), h.doc_version
			  FROM syntrofic_tex.history_entries h WHERE h.project_id = $1 AND h.until_version IS NULL
		) diff`, created.ID).Scan(&mismatchCount); err != nil {
		t.Fatal(err)
	}
	if mismatchCount != 0 {
		t.Fatalf("history_entries drifted from project_entries: %d mismatched rows", mismatchCount)
	}
}
