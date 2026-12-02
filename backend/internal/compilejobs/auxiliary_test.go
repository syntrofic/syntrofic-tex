package compilejobs

import (
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"os"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestCompileAuxiliariesAcrossRevisions(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_COMPILE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_COMPILE_TEST_DATABASE_URL to a disposable PostgreSQL database")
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
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	var random [12]byte
	rand.Read(random[:])
	owner := hex.EncodeToString(random[:])
	rand.Read(random[:])
	collaborator := hex.EncodeToString(random[:])
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users (id, issuer, subject) VALUES
		($1, 'compile-aux-test', $1), ($2, 'compile-aux-test', $2)`, owner, collaborator); err != nil {
		t.Fatal(err)
	}
	projectService := projects.New(db)
	project, err := projectService.Create(ctx, owner, "Compile auxiliary state", "blank")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM syntrofic_tex.projects WHERE id = $1`, project.ID)
		_, _ = db.ExecContext(ctx, `DELETE FROM syntrofic_tex.users WHERE id IN ($1,$2)`, owner, collaborator)
	}()
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_members (project_id,user_id,role)
		VALUES ($1,$2,'readAndWrite')`, project.ID, collaborator); err != nil {
		t.Fatal(err)
	}
	snapshot, err := projectService.Snapshot(ctx, owner, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Files = append(snapshot.Files, projects.SnapshotFile{Path: "refs.bib", Kind: "doc", Content: []byte("original")})
	service, err := New(db, projectService)
	if err != nil {
		t.Fatal(err)
	}

	claim := func(user string, input Input) (string, map[string][]byte) {
		t.Helper()
		id, err := service.submit(ctx, user, input, false)
		if err != nil {
			t.Fatal(err)
		}
		captured, err := service.claim(ctx, id, 1)
		if err != nil {
			t.Fatal(err)
		}
		return id, captured.AuxiliaryFiles
	}
	finish := func(id, content string) {
		t.Helper()
		result := Result{Status: StatusSuccess, Files: map[string][]byte{"output.pdf": []byte("%PDF-1.7")},
			AuxiliaryFiles: map[string][]byte{"output.toc": []byte(content)}}
		if err := service.finish(ctx, id, 1, result); err != nil {
			t.Fatal(err)
		}
	}

	first, cache := claim(owner, Input{Snapshot: snapshot})
	if len(cache) != 0 {
		t.Fatal("new project inherited auxiliary state")
	}
	finish(first, "first build")
	snapshot.Revision++
	snapshot.Files[0].Version++
	snapshot.Files[0].Content = []byte("changed TeX source")
	warm, cache := claim(owner, Input{Snapshot: snapshot})
	if got := string(cache["output.toc"]); got != "first build" {
		t.Fatalf("source edit inherited %q instead of the earlier auxiliaries", got)
	}
	if err := service.clearPreview(ctx, owner, project.ID); err != nil {
		t.Fatal(err)
	}
	finish(warm, "in flight before clearing")
	next, cache := claim(owner, Input{Snapshot: snapshot})
	if len(cache) != 0 {
		t.Fatal("finishing a build that was active during a clear repopulated its cache")
	}
	finish(next, "owner")
	other, cache := claim(collaborator, Input{Snapshot: snapshot})
	if len(cache) != 0 {
		t.Fatal("collaborator inherited the owner's cache")
	}
	finish(other, "collaborator")
	cold, cache := claim(owner, Input{Snapshot: snapshot, ColdCompile: true})
	if len(cache) != 0 {
		t.Fatal("explicit cold compile inherited an earlier cache")
	}
	finish(cold, "owner cold")
	snapshot.Files[len(snapshot.Files)-1].Content = []byte("updated bibliography")
	changed, cache := claim(owner, Input{Snapshot: snapshot})
	if len(cache) != 0 {
		t.Fatal("changed bibliography reused auxiliaries")
	}
	finish(changed, "new bibliography")
}
