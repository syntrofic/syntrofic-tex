package legacyimport

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/collab"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestImportAyakaleafProject(t *testing.T) {
	testImportAyakaleafProject(t, "")
}

func TestImportAyakaleafPostgresHistory(t *testing.T) {
	sourceURI := os.Getenv("SYNTROFIC_TEX_TEST_IMPORT_HISTORY_SOURCE_URL")
	if sourceURI == "" {
		t.Skip("set the separate disposable PostgreSQL history-source URL")
	}
	testImportAyakaleafProject(t, sourceURI)
}

func testImportAyakaleafProject(t *testing.T, sourceURI string) {
	t.Helper()
	mongoURI, pgURI := os.Getenv("SYNTROFIC_TEX_TEST_IMPORT_MONGO_URI"), os.Getenv("SYNTROFIC_TEX_TEST_IMPORT_DATABASE_URL")
	if mongoURI == "" || pgURI == "" {
		t.Skip("set local disposable MongoDB and PostgreSQL test URLs")
	}
	if sourceURI != "" && sourceURI == pgURI {
		t.Fatal("history fixture must use a separate disposable database from its target")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	mongoClient, err := mongo.Connect(options.Client().ApplyURI(mongoURI))
	must(t, err)
	source := mongoClient.Database("syntrofic_import_fixture_" + bson.NewObjectID().Hex())
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = source.Drop(cleanup)
		_ = mongoClient.Disconnect(cleanup)
	}()
	pg, err := postgres.Open(pgURI)
	must(t, err)
	defer pg.Close()
	must(t, postgres.Migrate(ctx, pg, slog.New(slog.NewTextHandler(io.Discard, nil))))
	files := t.TempDir()
	root, err := os.OpenRoot(files)
	must(t, err)
	defer root.Close()

	legacyOwner, legacyReviewer := bson.NewObjectID(), bson.NewObjectID()
	owner, reviewer := bson.NewObjectID().Hex(), bson.NewObjectID().Hex()
	pid, rid, did, fid := bson.NewObjectID(), bson.NewObjectID(), bson.NewObjectID(), bson.NewObjectID()
	historyID := pid.Hex()
	var historyValue any = historyID
	numericID := int32(binary.BigEndian.Uint32(pid[8:])&0x7FFFFFFE) + 1
	numChunks := []int32{23456, 23457}
	var historyDB *sql.DB
	if sourceURI != "" {
		historyDB, err = postgres.Open(sourceURI)
		must(t, err)
		defer historyDB.Close()
		historyID, historyValue = strconv.FormatInt(int64(numericID), 10), numericID
	}
	tid, reviewRoom, chatRoom := bson.NewObjectID(), bson.NewObjectID(), bson.NewObjectID()
	label, tag := bson.NewObjectID(), bson.NewObjectID()
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		db, err := postgres.Open(pgURI)
		if err != nil {
			return
		}
		defer db.Close()
		_, _ = db.ExecContext(cleanup, `DELETE FROM syntrofic_tex.projects WHERE id=$1`, pid.Hex())
		_, _ = db.ExecContext(cleanup, `DELETE FROM syntrofic_tex.users WHERE id IN ($1,$2)`, owner, reviewer)
	})
	issuer := "https://iam.example.test"
	_, err = pg.ExecContext(ctx, `INSERT INTO syntrofic_tex.users(id,issuer,subject) VALUES ($1,$3,$1),($2,$3,$2)`, owner, reviewer, issuer)
	must(t, err)
	at := time.Now().UTC().Truncate(time.Millisecond)
	data := []byte{0x00, 0x01, 0xff, '\r', '\n'}
	attachHash := writeBlob(t, files, historyID, data)
	text := "A🙂B\r\n"
	textHash := writeBlob(t, files, historyID, []byte(text))
	c1, c2 := bson.NewObjectID(), bson.NewObjectID()
	chunkIDs := []string{c1.Hex(), c2.Hex()}
	secondAuthors := map[string]any{"v2Authors": []string{legacyReviewer.Hex(), legacyOwner.Hex()}}
	if historyDB != nil {
		chunkIDs = []string{strconv.FormatInt(int64(numChunks[0]), 10), strconv.FormatInt(int64(numChunks[1]), 10)}
		secondAuthors = map[string]any{"authors": []any{94, nil, 73, 818}}
	}
	secondAuthors["operations"] = []any{
		map[string]any{"pathname": "original.tex", "newPathname": "main.tex"},
		map[string]any{"pathname": "main.tex", "textOperation": []any{1, map[string]any{"r": 2, "tracking": map[string]any{"type": "delete", "userId": legacyReviewer.Hex(), "ts": at}}, 3}},
		map[string]any{"pathname": "main.tex", "commentId": tid.Hex(), "ranges": []any{map[string]int{"pos": 0, "length": 4}}},
	}
	secondAuthors["timestamp"] = at.Add(time.Second)
	writeChunk(t, files, historyID, chunkIDs[0], map[string]any{
		"snapshot": map[string]any{"files": map[string]any{}},
		"changes": []any{
			map[string]any{"operations": []any{map[string]any{"pathname": "original.tex", "file": map[string]any{"hash": textHash}}, map[string]any{"pathname": "raw.bin", "file": map[string]any{"hash": attachHash}}}, "timestamp": at, "v2Authors": []string{legacyOwner.Hex()}},
			secondAuthors,
		},
	})
	rangesHash := writeBlob(t, files, historyID, []byte(`{"comments":[{"id":"`+tid.Hex()+`","ranges":[{"pos":0,"length":4}]}],"trackedChanges":[{"range":{"pos":1,"length":2},"tracking":{"type":"delete","userId":"`+legacyReviewer.Hex()+`","ts":"`+at.Format(time.RFC3339Nano)+`"}}]}`))
	writeChunk(t, files, historyID, chunkIDs[1], map[string]any{
		"snapshot": map[string]any{"files": map[string]any{
			"main.tex": map[string]any{"hash": textHash, "rangesHash": rangesHash}, "raw.bin": map[string]any{"hash": attachHash},
		}},
		"changes": []any{map[string]any{"operations": []any{
			map[string]any{"pathname": "main.tex", "commentId": tid.Hex(), "resolved": true},
		}, "timestamp": at.Add(2 * time.Second), "v2Authors": []string{legacyOwner.Hex()}}},
	})
	insert := func(collection string, documents ...any) {
		_, err := source.Collection(collection).InsertMany(ctx, documents)
		must(t, err)
	}
	insert("projects", bson.M{"_id": pid, "owner_ref": legacyOwner, "reviewer_refs": bson.A{legacyReviewer}, "archived": bson.A{legacyReviewer},
		"rootDoc_id": did, "name": "Migrated project", "lastUpdated": at.Add(2 * time.Second), "lastUpdatedBy": legacyOwner, "track_changes": bson.M{legacyReviewer.Hex(): true},
		"rootFolder": bson.A{bson.M{"_id": rid, "name": "rootFolder", "docs": bson.A{bson.M{"_id": did, "name": "main.tex"}}, "fileRefs": bson.A{bson.M{"_id": fid, "name": "raw.bin", "hash": attachHash}}}},
		"overleaf":   bson.M{"history": bson.M{"id": historyValue}},
	})
	insert("docs", bson.M{"_id": did, "project_id": pid, "lines": bson.A{"AB\r", ""}, "version": 2, "ranges": bson.M{
		"comments": bson.A{bson.M{"id": tid.Hex(), "op": bson.M{"c": "AB", "p": 0, "t": tid.Hex(), "resolved": true}}},
		"changes":  bson.A{bson.M{"op": bson.M{"d": "🙂", "p": 1}, "metadata": bson.M{"user_id": legacyReviewer.Hex(), "ts": at.Format(time.RFC3339Nano)}}},
	}})
	textRecord, _ := hex.DecodeString(textHash)
	fileRecord, _ := hex.DecodeString(attachHash)
	if historyDB == nil {
		insert("projectHistoryBlobs", bson.M{"_id": pid, "blobs": bson.M{textHash[:3]: bson.A{bson.M{"h": bson.Binary{Data: textRecord}, "b": len(text), "s": 6}}, attachHash[:3]: bson.A{bson.M{"h": bson.Binary{Data: fileRecord}, "b": len(data)}}}})
		insert("projectHistoryChunks", bson.M{"_id": c1, "projectId": pid, "state": "closed", "startVersion": 0, "endVersion": 2}, bson.M{"_id": c2, "projectId": pid, "state": "active", "startVersion": 2, "endVersion": 3})
	} else {
		defer func() {
			for _, table := range []string{"chunks", "pending_chunks", "old_chunks", "project_blobs"} {
				column := "doc_id"
				if table == "project_blobs" {
					column = "project_id"
				}
				_, _ = historyDB.ExecContext(context.Background(), "DELETE FROM public."+table+" WHERE "+column+"=$1", numericID)
			}
		}()
		preparePostgresFixture(t, ctx, historyDB, numericID, numChunks, at, textRecord, fileRecord, len(text), len(data))
		rangesObject := filepath.Join(files, "history", "overleaf-project-blobs", diskProjectKey(historyID), rangesHash[:2], rangesHash[2:])
		rangesData, err := os.ReadFile(rangesObject)
		must(t, err)
		writeTestFile(t, filepath.Join(files, "history", "overleaf-global-blobs", rangesHash[:2], rangesHash[2:4], rangesHash[4:]), rangesData)
		must(t, os.Remove(rangesObject))
		insert("projectHistoryGlobalBlobs", bson.M{"_id": rangesHash, "byteLength": len(rangesData)})
	}
	insert("projectHistoryLabels", bson.M{"_id": label, "project_id": pid, "user_id": legacyReviewer, "version": 2, "comment": "Review here", "created_at": at})
	insert("tags", bson.M{"_id": tag, "project_ids": bson.A{pid.Hex()}, "user_id": legacyReviewer.Hex(), "name": "My tag", "color": "#004400"})
	insert("rooms", bson.M{"_id": reviewRoom, "project_id": pid, "thread_id": tid, "resolved": bson.M{"user_id": legacyOwner.Hex(), "ts": at.Add(2 * time.Second)}}, bson.M{"_id": chatRoom, "project_id": pid})
	insert("messages", bson.M{"room_id": reviewRoom, "user_id": legacyReviewer, "timestamp": at.UnixMilli(), "content": "Check both glyphs"}, bson.M{"room_id": chatRoom, "user_id": legacyOwner, "timestamp": at.UnixMilli(), "content": "Project chat"})

	projectService := projects.NewWithImageStore(pg, nil)
	mapping := map[string]string{legacyOwner.Hex(): owner, legacyReviewer.Hex(): reviewer}
	imp, err := New(source, root, pg, projectService, "pinned-fixture", issuer, mapping)
	must(t, err)
	id := pid.Hex()
	if historyDB != nil {
		if _, err := imp.Run(ctx, id, false); err == nil || !strings.Contains(err.Error(), "SYNTROFIC_TEX_SOURCE_HISTORY_POSTGRES_URL") {
			t.Fatalf("numeric project's missing source database: %v", err)
		}
		must(t, imp.ConfigurePostgresHistory(historyDB, map[string]string{"94": reviewer, "73": owner}))
	}
	result, err := imp.Run(ctx, id, false)
	must(t, err)
	if result.Status != "ready" || result.Members != 2 || result.Documents != 1 || result.Attachments != 1 || result.History != 4 || result.Labels != 1 || result.Tags != 1 || result.Messages != 2 {
		t.Fatalf("dry run result = %+v", result)
	}
	if historyDB != nil && strings.Join(result.UnmappedAuthors, ",") != "818" || historyDB == nil && len(result.UnmappedAuthors) != 0 {
		t.Fatalf("unexpected unmapped author IDs: %+v", result.UnmappedAuthors)
	}
	var exists bool
	must(t, pg.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM syntrofic_tex.projects WHERE id=$1)`, id).Scan(&exists))
	if exists {
		t.Fatal("dry run wrote a project")
	}
	if _, err := New(source, root, pg, projectService, "pinned-fixture", issuer, map[string]string{legacyOwner.Hex(): reviewer, legacyReviewer.Hex(): reviewer}); err == nil {
		t.Fatal("accepted implicit account merge")
	}
	bad, err := New(source, root, pg, projectService, "pinned-fixture", issuer, map[string]string{legacyOwner.Hex(): owner})
	must(t, err)
	if _, err := bad.Run(ctx, id, true); err == nil || !strings.Contains(err.Error(), "missing explicit account mapping") {
		t.Fatalf("missing member accepted: %v", err)
	}
	result, err = imp.Run(ctx, id, true)
	must(t, err)
	if result.Status != "imported" {
		t.Fatalf("import = %+v", result)
	}
	result, err = imp.Run(ctx, id, true)
	must(t, err)
	if result.Status != "already_imported" {
		t.Fatalf("repeat import = %+v", result)
	}
	view, err := projectService.OpenProject(ctx, reviewer, id)
	must(t, err)
	if view.ID != id {
		t.Fatalf("project does not open for imported reviewer: %+v", view)
	}
	snapshot, err := projectService.Snapshot(ctx, owner, id)
	must(t, err)
	got := map[string][]byte{}
	for _, file := range snapshot.Files {
		got[file.Path] = file.Content
	}
	if !bytes.Equal(got["raw.bin"], data) || string(got["main.tex"]) != "AB\r\n" {
		t.Fatalf("changed application snapshot: %+v", got)
	}

	tx, err := pg.BeginTx(ctx, nil)
	must(t, err)
	defer tx.Rollback()
	old, err := collab.ReadHistoryReviewRanges(ctx, tx, id, 2, did.Hex())
	must(t, err)
	live, err := collab.ReadHistoryReviewRanges(ctx, tx, id, 3, did.Hex())
	must(t, err)
	checkRanges(t, old[did.Hex()], tid.Hex(), reviewer, false)
	checkRanges(t, live[did.Hex()], tid.Hex(), reviewer, true)
	var authors, conversation, oldPath, chat, role string
	var archived bool
	must(t, tx.QueryRowContext(ctx, `SELECT string_agg(author_id,',' ORDER BY ordinal) FROM syntrofic_tex.legacy_history_authors WHERE project_id=$1 AND version=2`, id).Scan(&authors))
	must(t, tx.QueryRowContext(ctx, `SELECT content FROM syntrofic_tex.review_messages WHERE project_id=$1 AND thread_id=$2`, id, tid.Hex()).Scan(&conversation))
	must(t, tx.QueryRowContext(ctx, `SELECT name FROM syntrofic_tex.history_entries WHERE project_id=$1 AND entry_id=$2 AND since_version=1`, id, did.Hex()).Scan(&oldPath))
	must(t, tx.QueryRowContext(ctx, `SELECT content FROM syntrofic_tex.project_chat_messages WHERE project_id=$1`, id).Scan(&chat))
	must(t, tx.QueryRowContext(ctx, `SELECT role,archived FROM syntrofic_tex.project_members WHERE project_id=$1 AND user_id=$2`, id, reviewer).Scan(&role, &archived))
	if authors != reviewer+","+owner || conversation != "Check both glyphs" || oldPath != "original.tex" || chat != "Project chat" || role != "review" || !archived {
		t.Fatalf("lost source metadata: %s %s %s %s %s %v", authors, conversation, oldPath, chat, role, archived)
	}
	must(t, tx.Rollback())
	_, err = source.Collection("projects").UpdateOne(ctx, bson.M{"_id": pid}, bson.M{"$set": bson.M{"name": "A later source rename"}})
	must(t, err)
	if _, err := imp.Run(ctx, id, true); err == nil || !strings.Contains(err.Error(), "changed since import") {
		t.Fatalf("replaced an imported live project: %v", err)
	}
}

func checkRanges(t *testing.T, r collab.HistoryReviewRanges, thread, author string, resolved bool) {
	t.Helper()
	if len(r.Comments) != 1 || r.Comments[0].ID != thread || r.Comments[0].Position != 0 || r.Comments[0].Length != 2 || r.Comments[0].Resolved != resolved {
		t.Fatalf("wrong restored comment: %+v", r.Comments)
	}
	if len(r.Changes) != 1 || r.Changes[0].Metadata.Author != author || r.Changes[0].Op.Position != 1 || r.Changes[0].Op.Delete == nil || *r.Changes[0].Op.Delete != "🙂" {
		t.Fatalf("wrong restored tracked deletion: %+v", r.Changes)
	}
}

func preparePostgresFixture(t *testing.T, ctx context.Context, db *sql.DB, project int32, chunks []int32, at time.Time, textHash, fileHash []byte, textBytes, fileBytes int) {
	t.Helper()
	_, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS public.chunks (
			id integer NOT NULL,doc_id integer NOT NULL,start_version integer NOT NULL,end_version integer NOT NULL,
			end_timestamp timestamp without time zone,closed boolean NOT NULL DEFAULT false,
			UNIQUE(doc_id,start_version),UNIQUE(doc_id,end_version));
		CREATE TABLE IF NOT EXISTS public.pending_chunks (
			id integer NOT NULL,doc_id integer NOT NULL,start_version integer,end_version integer,end_timestamp timestamp without time zone);
		CREATE TABLE IF NOT EXISTS public.old_chunks (
			chunk_id integer PRIMARY KEY,doc_id integer NOT NULL,start_version integer,end_version integer,end_timestamp timestamp without time zone,deleted_at timestamp without time zone);
		CREATE TABLE IF NOT EXISTS public.project_blobs (
			project_id integer NOT NULL,hash_bytes bytea NOT NULL,byte_length integer NOT NULL,string_length integer,
			PRIMARY KEY(project_id,hash_bytes));`)
	must(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO public.chunks(id,doc_id,start_version,end_version,end_timestamp,closed)
		VALUES ($2,$1,0,2,$4,true),($3,$1,2,3,$4,false)`, project, chunks[0], chunks[1], at)
	must(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO public.pending_chunks(id,doc_id,start_version,end_version) VALUES (900000003,$1,3,4)`, project)
	must(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO public.old_chunks(chunk_id,doc_id,start_version,end_version) VALUES ($2,$1,0,2)`, project, project)
	must(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO public.project_blobs(project_id,hash_bytes,byte_length,string_length)
		VALUES ($1,$2,$3,6),($1,$4,$5,NULL)`, project, textHash, textBytes, fileHash, fileBytes)
	must(t, err)
}

func writeBlob(t *testing.T, dir, id string, data []byte) string {
	t.Helper()
	hash := projects.GitBlobHash(data)
	writeTestFile(t, filepath.Join(dir, "history", "overleaf-project-blobs", diskProjectKey(id), hash[:2], hash[2:]), data)
	return hash
}

func writeChunk(t *testing.T, dir, projectID, chunkID string, raw map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	must(t, json.NewEncoder(w).Encode(raw))
	must(t, w.Close())
	writeTestFile(t, filepath.Join(dir, "history", "overleaf-chunks", diskProjectKey(projectID), chunkID), buf.Bytes())
}

func writeTestFile(t *testing.T, name string, data []byte) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(name), 0700))
	must(t, os.WriteFile(name, data, 0600))
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
