package remotesync

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	git "github.com/go-git/go-git/v6"
	gitconfig "github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration"
	"github.com/syntrofic/syntrofic-tex/backend/internal/gitbridge"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"golang.org/x/oauth2"
)

func TestRemoteSyncWithLocalGitea(t *testing.T) {
	dsn, base, token := os.Getenv("SYNTROFIC_TEX_REMOTE_SYNC_TEST_DATABASE_URL"), os.Getenv("SYNTROFIC_TEX_REMOTE_SYNC_TEST_GITEA_URL"), os.Getenv("SYNTROFIC_TEX_REMOTE_SYNC_TEST_GITEA_TOKEN")
	if dsn == "" {
		dsn = os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	}
	if dsn == "" || base == "" || token == "" {
		t.Skip("set local disposable PostgreSQL and Gitea test configuration")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	pg, err := postgres.Open(dsn)
	check(t, err)
	defer pg.Close()
	check(t, postgres.Migrate(ctx, pg, slog.New(slog.NewTextHandler(io.Discard, nil))))
	user := fmt.Sprintf("%024x", time.Now().UnixNano())
	_, err = pg.ExecContext(ctx, `INSERT INTO syntrofic_tex.users(id,issuer,subject,email,first_name) VALUES ($1,'https://auth.example.test',$1,'gitea@example.test','Gitea tester')`, user)
	check(t, err)
	t.Cleanup(func() {
		cleanup, err := postgres.Open(dsn)
		if err == nil {
			defer cleanup.Close()
			_, _ = cleanup.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, user)
			_, _ = cleanup.Exec(`DELETE FROM syntrofic_tex.users WHERE id=$1`, user)
		}
	})
	projectService := projects.NewWithImageStore(pg, nil)
	backend := projectService.GitProjectBackend(collaboration.NewStore(pg).ReplaceGitDocumentInTx)
	s, err := New(pg, backend, Config{PublicURL: "http://127.0.0.1:8080", CacheDir: t.TempDir(), TokenKey: make([]byte, 32), Providers: []ProviderConfig{{Name: Gitea, WebURL: base, ClientID: "fixture-oauth-client", ClientSecret: "fixture-oauth-secret"}}})
	check(t, err)
	provider := s.providers[Gitea]
	login, err := s.getIdentity(ctx, provider, token)
	check(t, err)
	creds := credential{Token: oauth2.Token{AccessToken: token}, Login: login}
	check(t, s.storeToken(ctx, pg, Gitea, user, creds))
	var encrypted []byte
	check(t, pg.QueryRowContext(ctx, `SELECT sealed FROM syntrofic_tex.remote_git_credentials WHERE provider='gitea' AND user_id=$1`, user).Scan(&encrypted))
	if strings.Contains(string(encrypted), token) {
		t.Fatal("provider token stored in plaintext")
	}
	created, err := projectService.Create(ctx, user, "Local Gitea integration", "blank")
	check(t, err)
	state, err := s.projectState(ctx, provider, created.ID, user)
	check(t, err)
	if state.Status != "need-export" {
		t.Fatalf("new project sync state = %+v", state)
	}
	repoName := "repository-" + user
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.api(cleanup, provider, token, "DELETE", "/repos/"+login+"/"+repoName, nil, nil)
	})
	check(t, s.export(ctx, provider, created.ID, user, exportRequest{Name: repoName}))
	state, err = s.projectState(ctx, provider, created.ID, user)
	check(t, err)
	if state.Status != "clean" || !strings.HasPrefix(state.Repository, login+"/") || state.Commit == "" {
		t.Fatalf("export state = %+v", state)
	}
	found := false
	for attempt := 0; attempt < 20 && !found; attempt++ {
		repos, err := s.repos(ctx, provider, token)
		check(t, err)
		for _, repo := range repos {
			found = found || repo.FullName == state.Repository
		}
		if !found {
			time.Sleep(200 * time.Millisecond)
		}
	}
	if !found {
		t.Fatal("exported repository not listed")
	}
	original, err := backend.Snapshot(ctx, created.ID, user, true)
	check(t, err)
	originalText := fileText(t, original.Files, "main.tex")
	writeRemote := func(content string) {
		remote, close, err := s.openRepo(ctx, provider, creds, state.Repository)
		check(t, err)
		defer close()
		head, err := remote.fetch(ctx, state.Branch)
		check(t, err)
		files, err := remote.files(head)
		check(t, err)
		files = replaceFile(files, "main.tex", content)
		next, err := remote.create(files, head, original, "fixture remote commit")
		check(t, err)
		check(t, remote.push(ctx, state.Branch, next, head))
	}
	writeRemote(originalText + "\nRemote tail")
	overview, err := s.overview(ctx, provider, created.ID, user)
	check(t, err)
	if len(overview.Commits) != 1 || overview.Commits[0].Message != "fixture remote commit" || overview.Diverged || overview.ProjectUpdated {
		t.Fatalf("pull preview = %+v", overview)
	}
	state, err = s.merge(ctx, provider, created.ID, user, "", false)
	check(t, err)
	pulled, err := backend.Snapshot(ctx, created.ID, user, true)
	check(t, err)
	if fileText(t, pulled.Files, "main.tex") != originalText+"\nRemote tail" {
		t.Fatal("remote edit did not reach the project")
	}
	webChange := func(content string) {
		current, err := backend.Snapshot(ctx, created.ID, user, true)
		check(t, err)
		files := replaceFile(current.Files, "main.tex", content)
		check(t, backend.SyncTree(ctx, created.ID, user, current.Revision, files, "browser-test", func(*sql.Tx, int64) error { return nil }))
	}
	webChange("Browser prefix\n" + originalText + "\nRemote tail")
	state, err = s.merge(ctx, provider, created.ID, user, "fixture project commit", false)
	check(t, err)
	archive, err := s.importProject(ctx, provider, user, importRequest{Name: "Imported Gitea project", FullName: state.Repository, DefaultBranchName: state.Branch})
	check(t, err)
	imported, err := backend.Snapshot(ctx, archive, user, true)
	check(t, err)
	if fileText(t, imported.Files, "main.tex") != "Browser prefix\n"+originalText+"\nRemote tail" {
		t.Fatal("imported project differs from pushed project")
	}
	webChange("Browser conflict")
	writeRemote("Provider conflict")
	state, err = s.merge(ctx, provider, created.ID, user, "conflicting edit", false)
	check(t, err)
	if state.Status != "conflict" || state.ConflictBranch == nil {
		t.Fatalf("expected conflict branch, got %+v", state)
	}
	after, err := backend.Snapshot(ctx, created.ID, user, true)
	check(t, err)
	if fileText(t, after.Files, "main.tex") != "Browser conflict" {
		t.Fatal("conflict overwrote the workspace")
	}
	stateAgain, err := s.merge(ctx, provider, created.ID, user, "check remote resolution", true)
	check(t, err)
	if stateAgain.Status != "conflict" {
		t.Fatal("accepted unresolved provider conflict")
	}
	func() {
		remote, close, err := s.openRepo(ctx, provider, creds, state.Repository)
		check(t, err)
		defer close()
		head, err := remote.fetch(ctx, state.Branch)
		check(t, err)
		branchHead, err := remote.fetch(ctx, *state.ConflictBranch)
		check(t, err)
		files, err := remote.files(head)
		check(t, err)
		files = replaceFile(files, "main.tex", "Both sides resolved")
		merged, err := remote.createWithParents(files, []plumbing.Hash{head, branchHead}, original, "Manual provider merge")
		check(t, err)
		check(t, remote.push(ctx, state.Branch, merged, head))
	}()
	stateAgain, err = s.merge(ctx, provider, created.ID, user, "read manually resolved merge", true)
	check(t, err)
	if stateAgain.Status != "clean" || stateAgain.ConflictBranch != nil {
		t.Fatalf("manual merge left a conflict: %+v", stateAgain)
	}
	resolved, err := backend.Snapshot(ctx, created.ID, user, true)
	check(t, err)
	if fileText(t, resolved.Files, "main.tex") != "Both sides resolved" {
		t.Fatal("manual provider merge wasn’t synchronized to the editor")
	}
	func() {
		remote, close, err := s.openRepo(ctx, provider, creds, state.Repository)
		check(t, err)
		defer close()
		files := replaceFile(resolved.Files, "main.tex", "Externally rewritten remote")
		next, err := remote.create(files, plumbing.ZeroHash, original, "External replacement history")
		check(t, err)
		branch, err := branchRef(state.Branch)
		check(t, err)
		local := plumbing.NewBranchReferenceName("local-provider-rewrite")
		check(t, remote.repo.Storer.SetReference(plumbing.NewHashReference(local, next)))
		check(t, remote.remote.PushContext(ctx, &git.PushOptions{ClientOptions: remote.opts, Force: true,
			RefSpecs: []gitconfig.RefSpec{gitconfig.RefSpec(local.String() + ":" + branch.String())}}))
	}()
	changes, err := s.overview(ctx, provider, created.ID, user)
	check(t, err)
	if !changes.Diverged {
		t.Fatal("remote history rewrite did not surface divergence")
	}
	afterRewrite, err := s.merge(ctx, provider, created.ID, user, "", false)
	check(t, err)
	if afterRewrite.Status != "clean" {
		t.Fatalf("rewritten branch did not resynchronize: %+v", afterRewrite)
	}
	rewritten, err := backend.Snapshot(ctx, created.ID, user, true)
	check(t, err)
	if fileText(t, rewritten.Files, "main.tex") != "Externally rewritten remote" {
		t.Fatal("rewritten remote did not update its linked project")
	}
}

func replaceFile(files []gitbridge.File, name, body string) []gitbridge.File {
	for idx, file := range files {
		if file.Path == name {
			files[idx].Content = []byte(body)
			return files
		}
	}
	return append(files, gitbridge.File{Path: name, Content: []byte(body)})
}
func fileText(t *testing.T, files []gitbridge.File, name string) string {
	t.Helper()
	for _, file := range files {
		if file.Path == name {
			return string(file.Content)
		}
	}
	t.Fatalf("project file %s missing", name)
	return ""
}
func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
