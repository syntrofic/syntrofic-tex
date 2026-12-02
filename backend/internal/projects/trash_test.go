package projects

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

func TestProjectTrashAndBatchZIP(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_TEST_TRASH_DATABASE_URL")
	if dsn == "" {
		t.Skip("set the isolated PostgreSQL project trash test database")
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
	owner, member := id(), id()
	_, err = db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users (id,issuer,subject)
		VALUES ($1,'test-trash',$1),($2,'test-trash',$2)`, owner, member)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id IN ($1,$2)`, owner, member)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id IN ($1,$2)`, owner, member)
	}()
	service := New(db)
	create := func(user, name string) string {
		t.Helper()
		project, err := service.Create(ctx, user, name, "blank")
		if err != nil {
			t.Fatal(err)
		}
		return project.ID
	}
	first := create(owner, "Shared draft")
	second := create(owner, "Shared draft")
	private := create(member, "Private draft")
	_, err = db.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_members (project_id,user_id,role)
		VALUES ($1,$2,'review')`, first, member)
	if err != nil {
		t.Fatal(err)
	}

	var deleted string
	service.sharing.publish = func(project string, change MembershipChange) {
		if change.Deleted {
			var hidden bool
			err := db.QueryRowContext(context.Background(), `SELECT deleted_at IS NOT NULL FROM syntrofic_tex.projects WHERE id=$1`, project).Scan(&hidden)
			if err != nil || !hidden {
				t.Fatalf("deletion event preceded commit: %v", err)
			}
			deleted = project
		}
	}
	mux := http.NewServeMux()
	service.Register(mux, func(r *http.Request) (string, bool) {
		user := r.Header.Get("X-Local-Test-User")
		return user, user != ""
	})
	request := func(user, method, path, payload string, expected int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(payload))
		req.Header.Set("X-Local-Test-User", user)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != expected {
			t.Fatalf("%s %s (%d): want %d", method, path, w.Code, expected)
		}
		return w
	}
	list := func(user, filter string) []DashboardProject {
		t.Helper()
		response := request(user, "POST", "/api/project", `{"filters":`+filter+`}`, 200)
		var result struct{ Projects []DashboardProject }
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result.Projects
	}
	contains := func(projects []DashboardProject, id string) bool {
		for _, item := range projects {
			if item.ID == id {
				return true
			}
		}
		return false
	}
	base := "/project/" + first
	request(member, "POST", base+"/archive", "", 200)
	request(member, "POST", base+"/trash", "", 200)
	if contains(list(member, `{"archived":true}`), first) || !contains(list(member, `{"trashed":true}`), first) ||
		contains(list(owner, `{"trashed":true}`), first) {
		t.Fatal("archive and trash are not mutually exclusive per account")
	}
	request(member, "DELETE", base, "", 403)
	request(member, "DELETE", base+"/trash", "", 200)
	if contains(list(member, `{"trashed":true}`), first) || !contains(list(member, `{}`), first) {
		t.Fatal("restore did not return the collaborator's project to the dashboard")
	}
	request(member, "POST", base+"/trash", "", 200)
	request(member, "POST", base+"/leave", "", 204)
	if contains(list(member, `{}`), first) || !contains(list(owner, `{}`), first) {
		t.Fatal("leaving as collaborator affected the owner's project")
	}

	batch := "/project/download/zip?project_ids="
	request("", "GET", batch+first, "", 401)
	request(owner, "GET", batch, "", 400)
	forbidden := request(owner, "GET", batch+first+","+private, "", 403)
	if strings.Contains(forbidden.Header().Get("Content-Type"), "zip") || bytes.HasPrefix(forbidden.Body.Bytes(), []byte("PK")) {
		t.Fatal("part of a denied ZIP was sent")
	}
	zipResult := request(owner, "GET", batch+first+","+second, "", 200)
	media, metadata, err := mime.ParseMediaType(zipResult.Header().Get("Content-Disposition"))
	if err != nil || media != "attachment" || metadata["filename"] != "Overleaf Projects (2 items).zip" {
		t.Fatalf("archive disposition: %v", err)
	}
	nested := readFixtureZIP(t, zipResult.Body.Bytes())
	for _, filename := range []string{"Shared draft.zip", "Shared draft (2).zip"} {
		files := readFixtureZIP(t, nested[filename])
		if len(files["main.tex"]) == 0 {
			t.Fatalf("missing source ZIP content for %s", filename)
		}
	}

	request(owner, "POST", base+"/trash", "", 200)
	request(owner, "DELETE", base, "", 200)
	if deleted != first || contains(list(owner, `{}`), first) || contains(list(owner, `{"trashed":true}`), first) {
		t.Fatal("owner deletion did not hide project from normal and trash views")
	}
	request(owner, "DELETE", base, "", 404)
	request(owner, "DELETE", base+"/trash", "", 404)
	request(owner, "GET", base+"/download/zip", "", 404)
	request(owner, "GET", batch+second+","+first, "", 404)
	var deletedAt time.Time
	var actor string
	var content int
	var allowed bool
	err = db.QueryRowContext(ctx, `
		SELECT deleted_at,deleted_by,
		       (SELECT count(*) FROM syntrofic_tex.project_entries WHERE project_id=$1 AND kind='doc'),
		       syntrofic_tex.project_membership_active($1,$2)
		  FROM syntrofic_tex.projects WHERE id=$1`, first, owner).Scan(&deletedAt, &actor, &content, &allowed)
	if err != nil || deletedAt.IsZero() || actor != owner || content == 0 || allowed {
		t.Fatalf("recovery data not retained behind ACL: %v", err)
	}
}

func readFixtureZIP(t *testing.T, payload []byte) map[string][]byte {
	t.Helper()
	archive, err := zip.NewReader(bytes.NewReader(payload), int64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}
	files := make(map[string][]byte, len(archive.File))
	for _, item := range archive.File {
		file, err := item.Open()
		if err != nil {
			t.Fatal(err)
		}
		bytes, err := io.ReadAll(file)
		_ = file.Close()
		if err != nil {
			t.Fatal(err)
		}
		files[item.Name] = bytes
	}
	return files
}
