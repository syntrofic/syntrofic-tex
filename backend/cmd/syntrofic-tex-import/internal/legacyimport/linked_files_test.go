package legacyimport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestImportLinkedFileSourcesAndHistoricalMetadata(t *testing.T) {
	mongoURL, pgURL := os.Getenv("SYNTROFIC_TEX_TEST_IMPORT_MONGO_URI"), os.Getenv("SYNTROFIC_TEX_TEST_IMPORT_DATABASE_URL")
	if mongoURL == "" || pgURL == "" {
		t.Skip("set native disposable MongoDB and PostgreSQL test URLs")
	}
	ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()
	client, err := mongo.Connect(options.Client().ApplyURI(mongoURL))
	must(t, err)
	mdb := client.Database("syntrofic_linked_import_fixture_" + bson.NewObjectID().Hex())
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = mdb.Drop(cleanup)
		_ = client.Disconnect(cleanup)
	}()
	db, err := postgres.Open(pgURL)
	must(t, err)
	defer db.Close()
	must(t, postgres.Migrate(ctx, db, slog.New(slog.DiscardHandler)))
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	must(t, err)
	defer root.Close()
	pid, rootID, docID, chunkID := bson.NewObjectID(), bson.NewObjectID(), bson.NewObjectID(), bson.NewObjectID()
	legacyOwner, legacyImporter := bson.NewObjectID(), bson.NewObjectID()
	owner, importer := bson.NewObjectID().Hex(), bson.NewObjectID().Hex()
	issuer := "https://casdoor.fixture"
	_, err = db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users(id,issuer,subject) VALUES($1,$3,$1),($2,$3,$2)`, owner, importer, issuer)
	must(t, err)
	defer func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE id=$1`, pid.Hex())
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id IN ($1,$2)`, owner, importer)
	}()
	insert := func(collection string, data bson.M) {
		t.Helper()
		_, err := mdb.Collection(collection).InsertOne(ctx, data)
		must(t, err)
	}
	at := time.Now().UTC().Truncate(time.Millisecond)
	frozen := []byte{0, 1, 2, 3, 4}
	hash := writeBlob(t, dir, pid.Hex(), frozen)
	sourceProject := bson.NewObjectID()
	badSecret := "synthetic-source-secret"
	originalURL := "https://files.example/current.csv?signature=" + badSecret
	historicURL := "https://files.example/old.csv"
	fileSources := []struct {
		name string
		from any
		want projects.LinkedReference
	}{
		{"linked.csv", bson.M{"provider": "url", "url": originalURL, "importedAt": at},
			projects.LinkedReference{Provider: "url", URL: originalURL, ImportedAt: at}},
		{"project.bin", bson.M{"provider": "project_file", "source_project_id": sourceProject, "source_entity_path": "/section/data.csv"},
			projects.LinkedReference{Provider: "project_file", SourceProject: sourceProject.Hex(), SourceEntity: "/section/data.csv"}},
		{"output.pdf", bson.M{"provider": "project_output_file", "source_project_id": sourceProject.Hex(), "source_output_file_path": "output.pdf",
			"build_id": "19d6c341530-878fff6cdab7fb0c", "clsiServerId": "original-worker"},
			projects.LinkedReference{Provider: "project_output_file", SourceProject: sourceProject.Hex(), SourceOutput: "output.pdf", BuildID: "19d6c341530-878fff6cdab7fb0c"}},
		{"zotero.bib", bson.M{"provider": "zotero", "group_id": "3456", "format": "biblatex", "importer_id": legacyImporter, "importedAt": at},
			projects.LinkedReference{Provider: "zotero", GroupID: "3456", Format: "biblatex", ImporterID: importer, ImportedAt: at}},
		{"mendeley.bib", bson.M{"provider": "mendeley", "group_id": nil, "importer_id": legacyImporter.Hex()},
			projects.LinkedReference{Provider: "mendeley", ImporterID: importer}},
		{"malformed.bin", bson.M{"provider": "url", "url": "https://embedded:" + badSecret + "@files.example/rejected.csv"},
			projects.LinkedReference{}},
		{"unmapped.bib", bson.M{"provider": "zotero", "importer_id": bson.NewObjectID()},
			projects.LinkedReference{}},
		{"invalid-group.bib", bson.M{"provider": "zotero", "importer_id": legacyImporter, "group_id": 3456},
			projects.LinkedReference{}},
	}
	var refs []bson.M
	fileIDs := map[string]string{}
	for _, file := range fileSources {
		id := bson.NewObjectID()
		fileIDs[file.name] = id.Hex()
		refs = append(refs, bson.M{"_id": id, "name": file.name, "hash": hash, "linkedFileData": file.from})
	}
	latest := at.Add(time.Minute)
	insert("projects", bson.M{"_id": pid, "name": "Imported linked files", "owner_ref": legacyOwner,
		"collaberator_refs": []bson.ObjectID{legacyImporter}, "lastUpdated": latest,
		"rootDoc_id": docID, "overleaf": bson.M{"history": bson.M{"id": pid.Hex()}},
		"rootFolder": []bson.M{{"_id": rootID, "name": "rootFolder", "fileRefs": refs,
			"docs": []bson.M{{"_id": docID, "name": "main.tex"}}}}})
	insert("docs", bson.M{"_id": docID, "project_id": pid, "lines": []string{"Document"}})
	insert("projectHistoryChunks", bson.M{"_id": chunkID, "projectId": pid, "startVersion": 0, "endVersion": 2, "state": "closed"})
	writeChunk(t, dir, pid.Hex(), chunkID.Hex(), map[string]any{
		"snapshot": map[string]any{"files": map[string]any{
			"linked.csv": map[string]any{"hash": hash, "byteLength": len(frozen), "metadata": map[string]any{"importedAt": at}},
			"project.bin": map[string]any{"hash": hash, "byteLength": len(frozen), "metadata": map[string]any{
				"provider": "project_file", "source_project_id": sourceProject.Hex(), "source_entity_path": "/section/old.csv",
			}},
			"main.tex": map[string]any{"content": "Document", "metadata": map[string]any{"main": true}},
		}},
		"changes": []any{
			map[string]any{"timestamp": at, "operations": []any{
				map[string]any{"pathname": "linked.csv", "metadata": map[string]any{"provider": "url", "url": historicURL, "importedAt": at}},
			}},
			map[string]any{"timestamp": at.Add(time.Second), "operations": []any{
				map[string]any{"pathname": "linked.csv", "metadata": map[string]any{}},
			}},
		},
	})
	service := projects.New(db)
	imp, err := New(mdb, root, db, service, "linked-files", issuer, map[string]string{legacyOwner.Hex(): owner, legacyImporter.Hex(): importer})
	must(t, err)
	result, err := imp.Run(ctx, pid.Hex(), false)
	must(t, err)
	if result.Status != "ready" || result.LinkedFiles != 5 || len(result.LinkedWarnings) != 3 {
		t.Fatalf("incorrect linked metadata inventory: %+v", result)
	}
	report, err := json.Marshal(result)
	must(t, err)
	if strings.Contains(string(report), badSecret) || strings.Contains(string(report), historicURL) {
		t.Fatal("import report disclosed linked source URLs or secrets")
	}
	result, err = imp.Run(ctx, pid.Hex(), true)
	must(t, err)
	if result.Status != "imported" {
		t.Fatal("linked project was not imported")
	}
	for _, file := range fileSources {
		var raw, body []byte
		must(t, db.QueryRowContext(ctx, `SELECT e.linked_reference,a.content FROM syntrofic_tex.project_entries e
			JOIN syntrofic_tex.project_attachments a ON (a.project_id,a.entry_id)=(e.project_id,e.id)
			WHERE (e.project_id,e.id)=($1,$2)`, pid.Hex(), fileIDs[file.name]).Scan(&raw, &body))
		if !bytes.Equal(body, frozen) {
			t.Fatal("linked metadata changed original file bytes")
		}
		if file.want.Provider == "" {
			if raw != nil {
				t.Fatal("unsupported metadata was persisted")
			}
			continue
		}
		var stored projects.LinkedReference
		must(t, json.Unmarshal(raw, &stored))
		if stored != file.want {
			t.Fatalf("unexpected imported metadata on %s", file.name)
		}
		if file.want.ImportedAt.IsZero() {
			var fields map[string]json.RawMessage
			must(t, json.Unmarshal(raw, &fields))
			if string(fields["importedAt"]) != "null" {
				t.Fatal("a missing source timestamp must allow the original creation-time fallback")
			}
		}
	}
	for revision, expected := range []string{"", historicURL, "", originalURL} {
		var stored string
		must(t, db.QueryRowContext(ctx, `SELECT coalesce(linked_reference->>'url','')
			FROM syntrofic_tex.history_entries WHERE (project_id,entry_id)=($1,$2) AND since_version<=$3
			AND (until_version IS NULL OR until_version>$3)`, pid.Hex(), fileIDs["linked.csv"], revision).Scan(&stored))
		if stored != expected {
			t.Fatalf("linked metadata was copied to an earlier source revision %d", revision)
		}
	}
	var originalProjectPath string
	must(t, db.QueryRowContext(ctx, `SELECT linked_reference->>'source_entity_path'
		FROM syntrofic_tex.history_entries WHERE (project_id,entry_id,since_version)=($1,$2,0)`,
		pid.Hex(), fileIDs["project.bin"]).Scan(&originalProjectPath))
	if originalProjectPath != "/section/old.csv" {
		t.Fatal("a link stored in the original history snapshot was lost")
	}
	if _, err := service.LinkedReference(ctx, owner, pid.Hex(), fileIDs["zotero.bib"]); !errors.Is(err, projects.ErrReferenceImporter) {
		t.Fatal("the original owner must not inherit a linked library's credentials")
	}
	bound, err := service.LinkedReference(ctx, importer, pid.Hex(), fileIDs["zotero.bib"])
	must(t, err)
	if bound.ImporterID != importer {
		t.Fatal("linked bibliography did not bind the explicitly mapped user")
	}
	again, err := imp.Run(ctx, pid.Hex(), true)
	must(t, err)
	if again.Status != "already_imported" {
		t.Fatal("linked project import was not idempotent")
	}
}
