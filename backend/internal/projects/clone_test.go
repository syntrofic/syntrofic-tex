package projects

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

func TestCloneProjectPreservesPrivateFilesAndImporter(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_TEST_PROJECTS_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_PROJECTS_DATABASE_URL to a local PostgreSQL database")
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
	owner, reader, outsider := id(), id(), id()
	if _, err := db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.users (id, issuer, subject)
		SELECT actor, 'project-copy-test', actor FROM unnest($1::text[]) actor`, []string{owner, reader, outsider}); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=ANY($1)`, []string{owner, reader, outsider})
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id=ANY($1)`, []string{owner, reader, outsider})
	}()
	s := New(db)
	original, err := s.Create(ctx, owner, "Shared source copy", "blank")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_members(project_id,user_id,role) VALUES ($1,$2,'readOnly')`, original.ID, reader); err != nil {
		t.Fatal(err)
	}
	folder, err := s.addEntry(ctx, owner, original.ID, "", "folder", "章节")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.addEntry(ctx, owner, original.ID, "", "folder", "空目录"); err != nil {
		t.Fatal(err)
	}
	main, err := s.addEntry(ctx, owner, original.ID, folder.id, "doc", "正文.tex")
	if err != nil {
		t.Fatal(err)
	}
	assets := []byte{1, 0, 255, 8}
	if _, err := s.saveEditorUpload(ctx, owner, original.ID, uploadDestination{parentID: folder.id, name: "binary.data"}, assets); err != nil {
		t.Fatal(err)
	}
	imported, err := s.SaveLinkedReference(ctx, owner, original.ID, folder.id, "remote.bib", "",
		LinkedReference{Provider: "zotero", GroupID: "42", Format: "bibtex"}, []byte("@book{test}"))
	if err != nil {
		t.Fatal(err)
	}
	const source = "\\documentclass{article}\n\\begin{document}复制测试\\end{document}"
	if _, err := db.ExecContext(ctx, `
		UPDATE syntrofic_tex.project_entries SET body=$3,version=9 WHERE project_id=$1 AND id=$2`,
		original.ID, main.id, source); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		UPDATE syntrofic_tex.projects SET root_doc_id=$2, compiler='xelatex', revision=revision+1 WHERE id=$1`,
		original.ID, main.id); err != nil {
		t.Fatal(err)
	}
	tag, foreignTag := id(), id()
	if _, err := db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_tags(id,user_id,name) VALUES ($1,$2,'My tag'),($3,$4,'Someone else tag')`,
		tag, reader, foreignTag, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := s.cloneProject(ctx, outsider, original.ID, "Unauthorized copy", nil); !errors.Is(err, ErrForbidden) {
		t.Fatalf("outsider could clone the source: %v", err)
	}
	mux := http.NewServeMux()
	s.Register(mux, func(*http.Request) (string, bool) { return reader, true })
	body, err := json.Marshal(map[string]any{
		"projectName": "  我的副本  ", "cloneHistory": true, "cloneRanges": true,
		"tags": []map[string]string{{"id": tag}, {"id": foreignTag}, {"id": tag}},
	})
	if err != nil {
		t.Fatal(err)
	}
	reply := httptest.NewRecorder()
	mux.ServeHTTP(reply, httptest.NewRequest(http.MethodPost, "/Project/"+original.ID+"/clone", bytes.NewReader(body)))
	var created clonedProject
	if reply.Code != http.StatusOK || json.Unmarshal(reply.Body.Bytes(), &created) != nil ||
		created.ID == "" || created.ID == original.ID || created.OwnerRef != reader || created.Name != "我的副本" {
		t.Fatalf("copy HTTP %d: %s", reply.Code, reply.Body.String())
	}
	snapshot, err := s.Snapshot(ctx, reader, created.ID)
	if err != nil || snapshot.Revision != 1 || snapshot.RootDocumentPath != "章节/正文.tex" ||
		snapshot.Compiler != "xelatex" || len(snapshot.Folders) != 1 || snapshot.Folders[0] != "章节" {
		t.Fatalf("wrong clone settings or history: %+v %v", snapshot, err)
	}
	for _, file := range snapshot.Files {
		switch file.Path {
		case "章节/正文.tex":
			if file.ID == main.id || file.Version != 0 || string(file.Content) != source {
				t.Fatal("copy did not start with a new document at the original content")
			}
		case "章节/binary.data":
			if !bytes.Equal(file.Content, assets) {
				t.Fatal("binary contents did not survive the copy")
			}
		}
	}
	project, err := s.OpenProject(ctx, reader, created.ID)
	if err != nil || len(project.RootFolder[0].Folders[0].Files) != 2 {
		t.Fatalf("cloned file tree unavailable: %v", err)
	}
	files := project.RootFolder[0].Folders[0].Files
	index := slices.IndexFunc(files, func(file File) bool { return file.Name == "remote.bib" })
	if index == -1 {
		t.Fatal("linked file is missing from the clone")
	}
	linked := files[index]
	if linked.ID == imported.ID || linked.LinkedFileData == nil ||
		*linked.LinkedFileData != *imported.LinkedFileData {
		t.Fatal("linked library did not preserve its source importer")
	}
	if _, err := s.LinkedReference(ctx, reader, created.ID, linked.ID); !errors.Is(err, ErrReferenceImporter) {
		t.Fatalf("cloning transferred library refresh permission: %v", err)
	}
	if _, err := s.OpenProject(ctx, owner, created.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("clone inherited source membership: %v", err)
	}
	tags, err := s.ListTags(ctx, reader)
	if err != nil || len(tags) != 1 || len(tags[0].ProjectIDs) != 1 || tags[0].ProjectIDs[0] != created.ID {
		t.Fatalf("clone tag assignment did not stay personal: %+v %v", tags, err)
	}
}
