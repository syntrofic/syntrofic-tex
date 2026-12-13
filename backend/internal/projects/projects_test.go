package projects

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

func TestProjectHTTPWorkflow(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_TEST_PROJECTS_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_PROJECTS_DATABASE_URL for the disposable PostgreSQL integration test")
	}
	ctx := t.Context()
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := postgres.Migrate(ctx, db, slog.Default()); err != nil {
		t.Fatal(err)
	}
	owner, reader, outsider := id(), id(), id()
	for _, user := range []string{owner, reader, outsider} {
		if _, err := db.ExecContext(ctx, `
			INSERT INTO syntrofic_tex.users (id, issuer, subject, email, first_name, last_name)
			VALUES ($1, 'http://localhost', $1, 'fixture@example.invalid', 'Ada', 'Lovelace')`, user); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		for _, user := range []string{owner, reader, outsider} {
			_, err := db.ExecContext(context.Background(), `DELETE FROM syntrofic_tex.projects WHERE owner_id = $1`, user)
			if err != nil {
				t.Error(err)
			}
			_, err = db.ExecContext(context.Background(), `DELETE FROM syntrofic_tex.users WHERE id = $1`, user)
			if err != nil {
				t.Error(err)
			}
		}
	}()

	service := New(db)
	mux := http.NewServeMux()
	service.Register(mux, func(r *http.Request) (string, bool) {
		authenticated := r.Header.Get("Test-User")
		return authenticated, authenticated != ""
	})
	request := func(user, method, path, body string, expected int, out any) []byte {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Test-User", user)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != expected {
			t.Fatalf("%s %s: got %d, expected %d (%s)", method, path, w.Code, expected, w.Body.String())
		}
		raw := w.Body.Bytes()
		if out != nil {
			if err := json.Unmarshal(raw, out); err != nil {
				t.Fatalf("%s %s: %v", method, path, err)
			}
		}
		return raw
	}

	request("", "POST", "/api/project", "{}", 401, nil)
	var created CreatedProject
	request(owner, "POST", "/project/new", `{"projectName":"  中文 Paper  ","template":"blank"}`, 200, &created)
	if created.OwnerRef != owner || created.Owner.ID != owner || !kernel.ValidObjectID(created.ID) {
		t.Fatalf("invalid project response: %+v", created)
	}
	base := "/project/" + created.ID
	var projects struct {
		TotalSize int
		Projects  []DashboardProject
	}
	request(owner, "POST", "/api/project", `{"filters":{"ownedByUser":true},"sort":{"by":"title","order":"asc"}}`, 200, &projects)
	if projects.TotalSize != 1 || projects.Projects[0].Name != "中文 Paper" || projects.Projects[0].Source != "owner" {
		t.Fatalf("incorrect dashboard response: %+v", projects)
	}
	request(outsider, "GET", base+"/entities", "", 403, nil)
	request(outsider, "POST", "/api/project", "{}", 200, &projects)
	if projects.TotalSize != 0 || len(projects.Projects) != 0 {
		t.Fatalf("dashboard exposed unrelated project: %+v", projects)
	}
	view, err := service.OpenProject(ctx, owner, created.ID)
	if err != nil || view.RootDocID == nil || len(view.RootFolder) != 1 || view.RootFolder[0].Name != "rootFolder" {
		t.Fatalf("open project: %+v, %v", view, err)
	}
	request(owner, "DELETE", base+"/folder/"+view.RootFolder[0].ID, "", 422, nil)
	doc, err := service.ReadDocument(ctx, owner, created.ID, *view.RootDocID)
	if err != nil || !strings.Contains(doc.Content, "\\title{中文 Paper}") || doc.Role != "owner" || doc.Version != 0 {
		t.Fatalf("read starter: %+v, %v", doc, err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_members (project_id, user_id, role) VALUES ($1, $2, 'readOnly')`, created.ID, reader); err != nil {
		t.Fatal(err)
	}
	request(reader, "POST", base+"/folder", `{"name":"denied"}`, 403, nil)
	request(reader, "GET", base+"/entities", "", 200, nil)
	request(reader, "POST", base+"/rename", `{"newProjectName":"denied"}`, 403, nil)
	request(owner, "POST", base+"/rename", `{"newProjectName":"Paper"}`, 200, nil)
	var folder Folder
	request(owner, "POST", base+"/folder", `{"name":"sections","parent_folder_id":null}`, 200, &folder)
	var child Folder
	request(owner, "POST", base+"/folder", fmt.Sprintf(`{"name":"sub","parent_folder_id":%q}`, folder.ID), 200, &child)
	request(owner, "POST", base+"/folder/"+folder.ID+"/move", fmt.Sprintf(`{"folder_id":%q}`, child.ID), 400, nil)
	request(owner, "POST", base+"/doc", `{"name":"../invalid.tex"}`, 400, nil)
	request(owner, "POST", base+"/doc", `{"name":"main.tex"}`, 400, nil)
	var newDoc Document
	request(owner, "POST", base+"/doc", fmt.Sprintf(`{"name":"intro.tex","parent_folder_id":%q}`, child.ID), 200, &newDoc)
	request(owner, "POST", base+"/doc/"+newDoc.ID+"/rename", `{"name":"body.tex"}`, 204, nil)
	request(owner, "POST", base+"/doc/"+newDoc.ID+"/move", fmt.Sprintf(`{"folder_id":%q}`, folder.ID), 204, nil)
	request(owner, "POST", base+"/settings", fmt.Sprintf(`{"rootDocId":%q,"compiler":"xelatex"}`, newDoc.ID), 204, nil)
	var entities struct {
		ProjectID string `json:"project_id"`
		Entities  []EntityPath
	}
	request(owner, "GET", base+"/entities", "", 200, &entities)
	if entities.ProjectID != created.ID ||
		!slices.Equal(entities.Entities, []EntityPath{{"/main.tex", "doc"}, {"/sections/body.tex", "doc"}}) {
		t.Fatalf("incorrect tree: %+v", entities)
	}
	var meta struct {
		ProjectID   string
		ProjectMeta map[string]documentMetadata
	}
	request(owner, "GET", base+"/metadata", "", 200, &meta)
	if meta.ProjectID != created.ID || !slices.Contains(meta.ProjectMeta[doc.ID].PackageNames, "graphicx") ||
		len(meta.ProjectMeta[doc.ID].Packages["graphicx"]) == 0 {
		t.Fatalf("metadata did not include upstream graphicx commands")
	}
	snapshot, err := service.Snapshot(ctx, reader, created.ID)
	if err != nil || snapshot.RootDocumentPath != "sections/body.tex" || snapshot.Compiler != "xelatex" || len(snapshot.Files) != 2 {
		t.Fatalf("snapshot mismatch: %+v, %v", snapshot, err)
	}
	archive := request(reader, "GET", base+"/download/zip", "", 200, nil)
	bundle, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatal(err)
	}
	for i, file := range bundle.File {
		reader, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(reader)
		reader.Close()
		if err != nil || file.Name != snapshot.Files[i].Path || !bytes.Equal(content, snapshot.Files[i].Content) {
			t.Fatalf("invalid archive entry: %s, %v", file.Name, err)
		}
	}
	request(owner, "DELETE", base+"/folder/"+folder.ID, "", 204, nil)
	view, err = service.OpenProject(ctx, owner, created.ID)
	if err != nil || view.RootDocID != nil {
		t.Fatalf("deleting folder failed to clear root doc: %+v, %v", view, err)
	}
	var tag, duplicate Tag
	request(owner, "POST", "/tag", `{"name":"Draft","color":"#112233"}`, 200, &tag)
	request(owner, "POST", "/tag", `{"name":"Draft","color":"#ffffff"}`, 200, &duplicate)
	if tag.ID != duplicate.ID || duplicate.Color == nil || *duplicate.Color != "#112233" {
		t.Fatalf("unexpected idempotent tag result: %+v %+v", tag, duplicate)
	}
	tagPath := "/tag/" + tag.ID
	request(outsider, "POST", tagPath+"/project/"+created.ID, "", 404, nil)
	request(owner, "POST", tagPath+"/projects", fmt.Sprintf(`{"projectIds":[%q,%q]}`, created.ID, id()), 404, nil)
	request(owner, "POST", tagPath+"/projects", fmt.Sprintf(`{"projectIds":[%q,%q]}`, created.ID, created.ID), 204, nil)
	request(owner, "POST", tagPath+"/edit", `{"name":"Reviewed","color":"hsl(52, 70%, 45%)"}`, 204, nil)
	request(owner, "POST", "/api/project", `{"filters":{"tag":"Reviewed"}}`, 200, &projects)
	if projects.TotalSize != 1 || projects.Projects[0].ID != created.ID {
		t.Fatalf("tag filter: %+v", projects)
	}
	var ownerTags, readerTags []Tag
	request(owner, "GET", "/tag", "", 200, &ownerTags)
	request(reader, "GET", "/tag", "", 200, &readerTags)
	if len(readerTags) != 0 || len(ownerTags) != 1 || !slices.Equal(ownerTags[0].ProjectIDs, []string{created.ID}) {
		t.Fatalf("tag membership: owner %+v reader %+v", ownerTags, readerTags)
	}
	request(owner, "POST", tagPath+"/projects/remove", fmt.Sprintf(`{"projectIds":[%q]}`, created.ID), 204, nil)
	request(owner, "POST", "/api/project", `{"filters":{"tag":"Reviewed"}}`, 200, &projects)
	if projects.TotalSize != 0 {
		t.Fatalf("tag remove: %+v", projects)
	}
	request(owner, "DELETE", tagPath, "", 204, nil)
	request(reader, "POST", base+"/archive", "", 200, nil)
	request(reader, "GET", "/user/projects", "", 200, &projects)
	if len(projects.Projects) != 0 {
		t.Fatalf("archived project still returned by /user/projects: %+v", projects)
	}
	request(owner, "POST", "/api/project", "{}", 200, &projects)
	if projects.Projects[0].Archived {
		t.Fatal("archiving for reader affected owner")
	}

	request(owner, "POST", "/project/new", `{"projectName":"Example","template":"example"}`, 200, &created)
	view, err = service.OpenProject(ctx, owner, created.ID)
	if err != nil || len(view.RootFolder[0].Docs) != 2 || len(view.RootFolder[0].Files) != 1 {
		t.Fatalf("example project is incomplete: %+v, %v", view, err)
	}
	path := "/project/" + created.ID + "/file/" + view.RootFolder[0].Files[0].ID
	asset := request(owner, "GET", path, "", 200, nil)
	expected, _, err := builtinFile("example-project-sp/frog.jpg")
	if err != nil || !bytes.Equal(asset, expected) {
		t.Fatal("example asset differs from upstream")
	}
	compileSnapshot, err := service.SnapshotForCompile(ctx, owner, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(compileSnapshot.Files, func(file SnapshotFile) bool { return file.Path == "frog.jpg" })
	if index < 0 {
		t.Fatal("bundled image missing from compile snapshot")
	}
	file := compileSnapshot.Files[index]
	if file.Image == nil || file.Image.Builtin != "example-project-sp/frog.jpg" || file.Content != nil {
		t.Fatalf("bundled image was not retained as a reference: %+v", file.Image)
	}
	retrieved, err := service.ResolveImage(ctx, file)
	if err != nil || !bytes.Equal(retrieved, expected) {
		t.Fatalf("bundled image could not be resolved: %v", err)
	}
}

func TestMetadataMatchesUpstreamSourceSyntax(t *testing.T) {
	catalog, err := metadataCatalog()
	if err != nil {
		t.Fatal(err)
	}
	got := extractMetadata(`\documentclass[twocolumn]{article}
\usepackage{graphicx, hyperref}
\RequirePackage{amsmath}
\caption{10\%}\label{fig:one}% \label{ignored}
\begin{lstlisting}[label={code:one},]`, catalog)
	if got.DocumentClass == nil || *got.DocumentClass != "article" ||
		!slices.Equal(got.Labels, []string{"fig:one", "code:one"}) ||
		!slices.Equal(got.PackageNames, []string{"graphicx", "hyperref", "amsmath"}) {
		t.Fatalf("unexpected metadata: %v %v %v", got.DocumentClass, got.Labels, got.PackageNames)
	}
}
