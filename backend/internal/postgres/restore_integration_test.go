package postgres_test

import (
	"bytes"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/textops"
	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestLocalLogicalBackupRestore(t *testing.T) {
	sourceURL := os.Getenv("SYNTROFIC_TEX_BACKUP_TEST_SOURCE_URL")
	restoreURL := os.Getenv("SYNTROFIC_TEX_BACKUP_TEST_TARGET_URL")
	if sourceURL == "" || restoreURL == "" {
		t.Skip("set two new local PostgreSQL databases to validate pg_dump and pg_restore")
	}
	ctx := t.Context()
	source, sourceName := openEmptyFixture(t, sourceURL)
	restored, targetName := openEmptyFixture(t, restoreURL)
	if sourceName == targetName {
		t.Fatal("backup source and target must be different disposable databases")
	}
	logger := slog.New(slog.DiscardHandler)
	if err := postgres.Migrate(ctx, source, logger); err != nil {
		t.Fatal(err)
	}
	if err := compilejobs.Migrate(ctx, source); err != nil {
		t.Fatal(err)
	}
	const owner = "164441509c290fef2e324ee1"
	const reader = "164441509c290fef2e324ee2"
	const stranger = "164441509c290fef2e324ee3"
	if _, err := source.ExecContext(ctx, `INSERT INTO syntrofic_tex.users(id,issuer,subject) VALUES
		($1,'local-backup-fixture',$1),($2,'local-backup-fixture',$2),($3,'local-backup-fixture',$3)`, owner, reader, stranger); err != nil {
		t.Fatal(err)
	}
	imageObjects := t.TempDir()
	projectService := projects.NewWithImageStore(source, localPrivateImageStore(t, imageObjects))
	project, err := projectService.Create(ctx, owner, "本地迁移恢复样例", "blank")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_members(project_id,user_id,role) VALUES($1,$2,'readOnly')`, project.ID, reader); err != nil {
		t.Fatal(err)
	}
	view, err := projectService.OpenProject(ctx, owner, project.ID)
	if err != nil || view.RootDocID == nil || len(view.RootFolder) != 1 {
		t.Fatalf("fixture project could not be read: %v", err)
	}
	docID := *view.RootDocID
	docName := collaboration.Name(project.ID, docID)
	original, err := projectService.ReadDocument(ctx, owner, project.ID, docID)
	if err != nil {
		t.Fatal(err)
	}
	change := "% Checked virtual-machine restore 中文🙂\n"
	if _, err := collaboration.NewStore(source).CommitTextOperations(ctx, docName, owner, original.Version,
		[]textops.Operation{{Position: 0, Insert: &change}}); err != nil {
		t.Fatal(err)
	}
	const url = "https://fixture.example/data.csv"
	const contents = "sample,value\nalpha,42\n"
	attachment, err := projectService.SaveLinkedReference(ctx, owner, project.ID, view.RootFolder[0].ID, "data.csv", "",
		projects.LinkedReference{Provider: "url", URL: url}, []byte(contents))
	if err != nil {
		t.Fatal(err)
	}
	picture, err := projectService.SaveLinkedReference(ctx, owner, project.ID, view.RootFolder[0].ID, "figure.png", "",
		projects.LinkedReference{Provider: "url", URL: "https://fixture.example/figure.png"}, localPNG(t))
	if err != nil {
		t.Fatal(err)
	}
	gitObjects := t.TempDir()
	gitOrigin := localGitRemote(t, projectService, source, gitObjects, project.ID, owner)
	gitCheckout := filepath.Join(t.TempDir(), "project")
	gitCommand(t, t.TempDir(), "clone", "--quiet", gitOrigin, gitCheckout)
	if err := os.WriteFile(filepath.Join(gitCheckout, "git-restore.txt"), []byte("from a Git push\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitCommand(t, gitCheckout, "add", "git-restore.txt")
	gitCommand(t, gitCheckout, "-c", "user.name=Restore Fixture", "-c", "user.email=restore@example.test",
		"commit", "--quiet", "-m", "Preserved fixture commit")
	gitCommand(t, gitCheckout, "push", "--quiet", "origin", "HEAD")
	gitHead := gitCommand(t, gitCheckout, "rev-parse", "HEAD")
	sourceSequence, sourceState, err := collaboration.NewStore(source).ReadState(ctx, docName)
	if err != nil || sourceSequence <= 0 || len(sourceState) == 0 {
		t.Fatalf("fixture does not have a saved collaboration state: %v", err)
	}
	before, err := projectService.Snapshot(ctx, owner, project.ID)
	if err != nil {
		t.Fatal(err)
	}

	bundle := filepath.Join(t.TempDir(), "project.backup")
	runPostgresTool(t, sourceURL, "pg_dump", "--format=custom", "--no-owner", "--no-privileges", "--file", bundle)
	restoredGit, restoredImages := t.TempDir(), t.TempDir()
	if err := os.CopyFS(restoredGit, os.DirFS(gitObjects)); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(restoredImages, os.DirFS(imageObjects)); err != nil {
		t.Fatal(err)
	}
	runPostgresTool(t, restoreURL, "pg_restore", "--exit-on-error", "--no-owner", "--no-privileges", "--dbname", targetName, bundle)
	if err := postgres.Migrate(ctx, restored, logger); err != nil {
		t.Fatalf("application migration after logical restore failed: %v", err)
	}
	if err := compilejobs.Migrate(ctx, restored); err != nil {
		t.Fatalf("queue migration after logical restore failed: %v", err)
	}
	restoredProjects := projects.NewWithImageStore(restored, localPrivateImageStore(t, restoredImages))
	after, err := restoredProjects.Snapshot(ctx, owner, project.ID)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("compile snapshot differs after restore: %v", err)
	}
	sequence, state, err := collaboration.NewStore(restored).ReadState(ctx, docName)
	if err != nil || sequence != sourceSequence || !bytes.Equal(state, sourceState) {
		t.Fatalf("saved collaboration state differs after restore: %v", err)
	}
	read, err := restoredProjects.ReadDocument(ctx, reader, project.ID, docID)
	if err != nil || !strings.HasPrefix(read.Content, change) || read.Role != "readOnly" {
		t.Fatalf("restored reader did not see the saved edit and original role: %v", err)
	}
	if _, err := restoredProjects.OpenProject(ctx, stranger, project.ID); !errors.Is(err, projects.ErrForbidden) {
		t.Fatalf("unrelated account could read a restored project: %v", err)
	}
	ref, err := restoredProjects.LinkedReference(ctx, owner, project.ID, attachment.ID)
	if err != nil || ref.URL != url {
		t.Fatalf("linked attachment source differs after restore: %v", err)
	}
	if body, err := restoredProjects.LinkedSourceFile(ctx, reader, project.ID, "data.csv"); err != nil || string(body) != contents {
		t.Fatalf("linked attachment contents differ after restore: %v", err)
	}
	if body, err := restoredProjects.LinkedSourceFile(ctx, reader, project.ID, picture.Name); err != nil || !bytes.Equal(body, localPNG(t)) {
		t.Fatalf("private image differs after restore: %v", err)
	}
	resumedOrigin := localGitRemote(t, restoredProjects, restored, restoredGit, project.ID, owner)
	resumedCheckout := filepath.Join(t.TempDir(), "project")
	gitCommand(t, t.TempDir(), "clone", "--quiet", resumedOrigin, resumedCheckout)
	if resumedHead := gitCommand(t, resumedCheckout, "rev-parse", "HEAD"); resumedHead != gitHead ||
		gitCommand(t, resumedCheckout, "log", "-1", "--format=%s") != "Preserved fixture commit" {
		t.Fatal("Git Bridge did not restore the existing branch and commit")
	}
	var earlier string
	if err := restored.QueryRowContext(ctx, `SELECT body FROM syntrofic_tex.history_entries
		WHERE project_id=$1 AND entry_id=$2 AND since_version<=1 ORDER BY since_version DESC LIMIT 1`, project.ID, docID).Scan(&earlier); err != nil || earlier != original.Content {
		t.Fatalf("prior document revision differs after restore: %v", err)
	}
}

func openEmptyFixture(t *testing.T, dsn string) (*sql.DB, string) {
	t.Helper()
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var name string
	var empty bool
	if err := db.QueryRowContext(t.Context(), `SELECT current_database(),NOT EXISTS(
		SELECT 1 FROM pg_namespace WHERE nspname='syntrofic_tex')`).Scan(&name, &empty); err != nil || !empty {
		t.Fatalf("restore test requires unused disposable databases: %v", err)
	}
	return db, name
}

func runPostgresTool(t *testing.T, dsn, tool string, arguments ...string) {
	t.Helper()
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid PostgreSQL fixture connection")
	}
	command := exec.CommandContext(t.Context(), tool, arguments...)
	command.Env = append(os.Environ(), "PGHOST="+config.Host, "PGPORT="+strconv.Itoa(int(config.Port)),
		"PGUSER="+config.User, "PGPASSWORD="+config.Password, "PGDATABASE="+config.Database,
		"PGSSLMODE=prefer", "PGAPPNAME=syntrofic-tex-restore-test")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("%s failed: %v\n%s", tool, err, output)
	}
}
