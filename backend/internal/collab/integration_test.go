package collab

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/persist"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestCollaborationWritesPersistUntilProjectSnapshot(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_COLLAB_TEST_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_COLLAB_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	if err := postgres.Migrate(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	seedUser := func() string {
		var randomID [12]byte
		_, _ = rand.Read(randomID[:])
		id := hex.EncodeToString(randomID[:])
		_, err := db.ExecContext(ctx, `
			INSERT INTO syntrofic_tex.users (id, issuer, subject) VALUES ($1, 'test', $1)`, id)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	owner, reader, stranger := seedUser(), seedUser(), seedUser()
	projectService := projects.New(db)
	project, err := projectService.Create(ctx, owner, "Collaboration fixture", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupDB, err := postgres.Open(dsn)
		if err != nil {
			return
		}
		defer cleanupDB.Close()
		_, _ = cleanupDB.Exec("DELETE FROM syntrofic_tex.projects WHERE id = $1", project.ID)
		_, _ = cleanupDB.Exec("DELETE FROM syntrofic_tex.users WHERE id IN ($1, $2, $3)", owner, reader, stranger)
	})
	if _, err := db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_members (project_id, user_id, role)
		VALUES ($1, $2, 'readOnly')`, project.ID, reader); err != nil {
		t.Fatal(err)
	}
	view, err := projectService.OpenProject(ctx, owner, project.ID)
	if err != nil || view.RootDocID == nil {
		t.Fatalf("project root: %v", err)
	}
	path := "/api/project/" + project.ID + "/doc/" + *view.RootDocID + "/collaboration"

	router := http.NewServeMux()
	RegisterDocumentRoutes(router, NewStore(db), projectService, func(r *http.Request) (string, bool) {
		user := r.Header.Get("X-Test-User")
		return user, user != ""
	})
	send := func(method, user string, payload []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(payload))
		req.Header.Set("X-Test-User", user)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		return response
	}
	expect := func(response *httptest.ResponseRecorder, status int) []byte {
		if response.Code != status {
			t.Fatalf("HTTP %d; expected %d; %s", response.Code, status, response.Body)
		}
		return response.Body.Bytes()
	}
	expect(send("GET", "", nil), http.StatusUnauthorized)
	expect(send("GET", stranger, nil), http.StatusNotFound)
	base := expect(send("GET", reader, nil), http.StatusOK)
	expect(send("POST", reader, base), http.StatusForbidden)

	makeChange := func(prefix string) []byte {
		doc := ygo.NewDoc()
		if err := ygo.ApplyUpdate(doc, base); err != nil {
			t.Fatal(err)
		}
		body := ygo.NewText(doc, "latex")
		change := doc.WriteTxn()
		err := body.Insert(change, 0, prefix)
		change.Commit()
		if err != nil {
			t.Fatal(err)
		}
		return ygo.EncodeStateAsUpdate(doc)
	}
	first, second := makeChange("中文🧪"), makeChange("并发🚀")
	results := make(chan *httptest.ResponseRecorder, 2)
	var writes sync.WaitGroup
	for _, update := range [][]byte{first, second} {
		writes.Go(func() { results <- send("POST", owner, update) })
	}
	writes.Wait()
	close(results)
	for response := range results {
		expect(response, http.StatusNoContent)
		if response.Header().Get("X-Document-Sequence") == "" {
			t.Fatal("save response omitted the stored sequence")
		}
	}
	expect(send("POST", owner, first), http.StatusNoContent)
	expect(send("POST", owner, []byte{0xff}), http.StatusConflict)

	reopened, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	reloaded, err := persist.LoadDoc(ctx, NewStore(reopened), Name(project.ID, *view.RootDocID), ygo.Options{})
	if err != nil {
		t.Fatal(err)
	}
	content := ygo.NewText(reloaded, "latex").String()
	if strings.Count(content, "中文🧪") != 1 || strings.Count(content, "并发🚀") != 1 {
		t.Fatalf("reopened data does not contain exactly one of both edits: %q", content)
	}
	snapshot, err := projectService.Snapshot(ctx, owner, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Revision != 3 || len(snapshot.Files) != 1 || string(snapshot.Files[0].Content) != content {
		t.Fatalf("compile snapshot does not reflect exactly two committed edits: revision=%d files=%d", snapshot.Revision, len(snapshot.Files))
	}

	// Verify Yjs CRDT sanitization rejects non-plain-text mutations (extra root maps, rich-text formatting, embeds).
	_, latestState, err := NewStore(reopened).ReadState(ctx, Name(project.ID, *view.RootDocID))
	if err != nil {
		t.Fatal(err)
	}
	for label, craft := range map[string]func(*ygo.Doc, *ygo.Text){
		"extra_root_map": func(d *ygo.Doc, _ *ygo.Text) {
			m := ygo.NewMap(d, "evil")
			txn := d.WriteTxn()
			m.Set(txn, "k", "v")
			txn.Commit()
		},
		"rich_text_format": func(d *ygo.Doc, txt *ygo.Text) {
			txn := d.WriteTxn()
			_ = txt.Format(txn, 0, 1, ygo.Attrs{"bold": true})
			txn.Commit()
		},
		"embed": func(d *ygo.Doc, txt *ygo.Text) {
			txn := d.WriteTxn()
			_ = txt.InsertEmbed(txn, 0, map[string]any{"img": "x"})
			txn.Commit()
		},
	} {
		evilDoc := ygo.NewDoc()
		if err := ygo.ApplyUpdate(evilDoc, latestState); err != nil {
			t.Fatal(err)
		}
		evilText := ygo.NewText(evilDoc, "latex")
		var delta []byte
		evilDoc.OnUpdate(func(u []byte, _ any) { delta = append([]byte(nil), u...) })
		craft(evilDoc, evilText)
		if resp := send("POST", owner, delta); resp.Code != http.StatusConflict {
			t.Fatalf("malicious CRDT update %q returned HTTP %d, want 409", label, resp.Code)
		}
	}

	// Verify no-op CRDT tombstone update updates sequence without incrementing project revision.
	tombDoc := ygo.NewDoc()
	if err := ygo.ApplyUpdate(tombDoc, latestState); err != nil {
		t.Fatal(err)
	}
	tombText := ygo.NewText(tombDoc, "latex")
	var tombDelta []byte
	tombDoc.OnUpdate(func(u []byte, _ any) { tombDelta = append([]byte(nil), u...) })
	txn := tombDoc.WriteTxn()
	_ = tombText.Insert(txn, 0, "X")
	_ = tombText.Delete(txn, 0, 1)
	txn.Commit()
	expect(send("POST", owner, tombDelta), http.StatusNoContent)
	afterTomb, err := projectService.Snapshot(ctx, owner, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterTomb.Revision != 3 {
		t.Fatalf("no-op CRDT tombstone update bumped project revision to %d, want 3", afterTomb.Revision)
	}
}
