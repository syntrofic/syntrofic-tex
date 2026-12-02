package projects_test

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration"
	"github.com/syntrofic/syntrofic-tex/backend/internal/gitbridge"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestGitPushUpdatesProjectAndHeadTogether(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_GIT_PROJECT_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_GIT_PROJECT_TEST_DATABASE_URL to a disposable PostgreSQL database")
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
	var token [12]byte
	rand.Read(token[:])
	owner := hex.EncodeToString(token[:])
	rand.Read(token[:])
	reader := hex.EncodeToString(token[:])
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users (id,issuer,subject)
		VALUES ($1,'git-project-test',$1), ($2,'git-project-test',$2)`, owner, reader); err != nil {
		t.Fatal(err)
	}
	service := projects.New(db)
	project, err := service.Create(ctx, owner, "Native Git changes", "blank")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE id = $1`, project.ID)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id IN ($1,$2)`, owner, reader)
	}()
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_members (project_id,user_id,role)
		VALUES ($1,$2,'readOnly')`, project.ID, reader); err != nil {
		t.Fatal(err)
	}
	bridge := service.GitProjectBackend(collaboration.NewStore(db).ReplaceGitDocumentInTx)
	initial, err := bridge.Snapshot(ctx, project.ID, reader, false)
	if err != nil || initial.State.Branch != "main" || len(initial.Files) != 1 || initial.Files[0].Path != "main.tex" {
		t.Fatalf("unexpected initial snapshot %+v: %v", initial.State, err)
	}
	initialProject, err := service.Snapshot(ctx, owner, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	initialMainID := initialProject.Files[0].ID
	first := gitbridge.State{Head: strings.Repeat("1", 40), Branch: "main", Revision: initial.Revision}
	if err := bridge.RecordHead(ctx, project.ID, reader, initial.State, first); err != nil {
		t.Fatal(err)
	}
	if err := bridge.RecordHead(ctx, project.ID, reader, initial.State, first); !errors.Is(err, gitbridge.ErrConflict) {
		t.Fatalf("initial head CAS was reused: %v", err)
	}
	assets := []byte{0x00, 0xe8, 0xff}
	firstPush := gitbridge.Push{Before: first, Head: strings.Repeat("2", 40), Files: []gitbridge.File{
		{Path: "main.tex", Content: []byte("论文修改 🌿\r\n")},
		{Path: "章节/新.tex", Content: []byte("新文件\n")},
		{Path: "binary.bin", Content: assets},
	}}
	if err := bridge.Apply(ctx, project.ID, reader, firstPush); !errors.Is(err, gitbridge.ErrForbidden) {
		t.Fatalf("read-only member could push: %v", err)
	}
	if err := bridge.Apply(ctx, project.ID, owner, firstPush); err != nil {
		t.Fatal(err)
	}
	current, err := bridge.Snapshot(ctx, project.ID, reader, false)
	if err != nil || current.State.Head != firstPush.Head || current.Revision != initial.Revision+1 ||
		current.State.Revision != current.Revision || len(current.Files) != 3 || !bytes.Equal(current.Files[0].Content, assets) {
		t.Fatalf("files and head were not applied together: %+v %v", current.State, err)
	}
	secondPush := firstPush
	secondPush.Before, secondPush.Head = current.State, strings.Repeat("3", 40)
	secondPush.Files[0].Content = []byte("论文第二次修改 🌿\r\n")
	secondPush.Files[1].Content = []byte("同一次 push 修改两份正文\n")
	if err := bridge.Apply(ctx, project.ID, owner, secondPush); err != nil {
		t.Fatal(err)
	}
	final, err := service.Snapshot(ctx, owner, project.ID)
	if err != nil || final.Revision != current.Revision+1 || final.Files[1].ID != initialMainID ||
		!bytes.Equal(final.Files[1].Content, secondPush.Files[0].Content) {
		t.Fatalf("second push did not preserve document identity, bytes and one revision: revision %d, %v", final.Revision, err)
	}
	if err := bridge.Apply(ctx, project.ID, owner, secondPush); !errors.Is(err, gitbridge.ErrConflict) {
		t.Fatalf("stale Git push was accepted: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE syntrofic_tex.projects SET revision=revision+1 WHERE id=$1`, project.ID); err != nil {
		t.Fatal(err)
	}
	advanced := gitbridge.State{Head: secondPush.Head, Branch: "main", Revision: final.Revision}
	next := gitbridge.Push{Before: advanced, Head: strings.Repeat("4", 40), Files: secondPush.Files}
	if err := bridge.Apply(ctx, project.ID, owner, next); !errors.Is(err, gitbridge.ErrConflict) {
		t.Fatalf("push replaced a newer online edit: %v", err)
	}
}
