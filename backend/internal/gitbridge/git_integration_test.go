package gitbridge

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
)

const testProject = "61d572ebe82bc5c2807a6a61"

type fixtureProject struct {
	mu        sync.Mutex
	snapshot  Snapshot
	forceRace bool
}

func (p *fixtureProject) Snapshot(_ context.Context, project, user string, write bool) (Snapshot, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if project != testProject || user == "outsider" {
		return Snapshot{}, ErrNotFound
	}
	if write && user != "owner" {
		return Snapshot{}, ErrForbidden
	}
	return p.snapshot, nil
}

func (p *fixtureProject) RecordHead(_ context.Context, project, user string, expected, next State) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.snapshot.State != expected || p.snapshot.Revision != next.Revision {
		return ErrConflict
	}
	p.snapshot.State = next
	return nil
}

func (p *fixtureProject) Apply(_ context.Context, project, user string, push Push) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.forceRace {
		p.forceRace = false
		p.snapshot.Revision++
		p.snapshot.Files = append(p.snapshot.Files, File{Path: "concurrent.tex", Content: []byte("edited in the browser")})
	}
	if p.snapshot.State != push.Before || p.snapshot.Revision != push.Before.Revision {
		return ErrConflict
	}
	main := false
	for _, file := range push.Files {
		if file.Path == "main.tex" {
			main = true
		}
	}
	if !main {
		return ErrInvalid
	}
	p.snapshot.Revision++
	p.snapshot.State = State{Branch: push.Before.Branch, Head: push.Head, Revision: p.snapshot.Revision}
	p.snapshot.Files = push.Files
	p.snapshot.Updated = p.snapshot.Updated.Add(time.Second)
	return nil
}

func (p *fixtureProject) changeInBrowser(content string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.snapshot.Revision++
	p.snapshot.Updated = p.snapshot.Updated.Add(time.Second)
	p.snapshot.Files = append([]File(nil), p.snapshot.Files...)
	for idx, file := range p.snapshot.Files {
		if file.Path == "main.tex" {
			p.snapshot.Files[idx].Content = []byte(content)
		}
	}
}

func fixtureServer(t *testing.T, storage string, p *fixtureProject) *httptest.Server {
	t.Helper()
	authenticate := func(_ context.Context, token string) (string, error) {
		switch token {
		case "fixture-owner", "fixture-viewer", "fixture-outsider":
			return strings.TrimPrefix(token, "fixture-"), nil
		default:
			return "", ErrForbidden
		}
	}
	bridge, err := New(storage, authenticate, p)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	bridge.Register(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func TestNativeGitSmartHTTP(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("native Git client is unavailable")
	}
	p := &fixtureProject{snapshot: Snapshot{Revision: 1, Updated: time.Unix(10000, 0), AuthorName: "Fixture Author", AuthorEmail: "author@example.test", Files: []File{{Path: "main.tex", Content: []byte("project source\n")}, {Path: "img/raw.bin", Content: []byte{0, 255, 0, 13, 10}}}}}
	storage := t.TempDir()
	server := fixtureServer(t, storage, p)
	badSuffixes := []string{"/git/api/v0/docs/" + testProject, "/git/metrics", "/git/" + testProject + "/HEAD", "/git/" + strings.ToUpper(testProject) + "/info/refs?service=git-upload-pack"}
	for _, suffix := range badSuffixes {
		response, err := http.Get(server.URL + suffix)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusNotFound {
			t.Fatalf("git endpoint %s returned %d", suffix, response.StatusCode)
		}
	}
	response, err := http.Get(server.URL + "/git/" + testProject + "/info/refs?service=git-upload-pack")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 401 || response.Header.Get("WWW-Authenticate") == "" {
		t.Fatalf("unauthenticated response = %v", response.Status)
	}

	remote := remoteURL(server, "owner", false)
	base := t.TempDir()
	ownerClone, otherClone := filepath.Join(base, "owner"), filepath.Join(base, "other")
	runGit(t, base, "-c", "protocol.version=2", "clone", remote, ownerClone)
	runGit(t, base, "-c", "protocol.version=0", "clone", remoteURL(server, "owner", true), otherClone)
	if branch := runGit(t, ownerClone, "branch", "--show-current"); branch != "main" {
		t.Fatalf("native clone used %q", branch)
	}
	initial := runGit(t, ownerClone, "rev-parse", "HEAD")
	if other := runGit(t, otherClone, "rev-parse", "HEAD"); other != initial {
		t.Fatal("same project revision received different commits")
	}
	matchFile(t, ownerClone, "img/raw.bin", []byte{0, 255, 0, 13, 10})
	matchFile(t, ownerClone, "main.tex", []byte("project source\n"))

	newFile(t, ownerClone, "chapters/new.tex", []byte("native Git push\r\n"))
	runGit(t, ownerClone, "add", ".")
	runGit(t, ownerClone, "commit", "-m", "editor commit")
	pushed := runGit(t, ownerClone, "rev-parse", "HEAD")
	runGit(t, ownerClone, "push", "origin", "main")
	if current := runGit(t, ownerClone, "ls-remote", "origin", "refs/heads/main"); !strings.HasPrefix(current, pushed) {
		t.Fatal("push did not retain its original commit ID")
	}
	p.changeInBrowser("browser changes after Git\n")
	runGit(t, otherClone, "pull", "--ff-only")
	matchFile(t, otherClone, "chapters/new.tex", []byte("native Git push\r\n"))
	matchFile(t, otherClone, "main.tex", []byte("browser changes after Git\n"))
	if branch := runGit(t, otherClone, "rev-parse", "HEAD^"); branch != pushed {
		t.Fatalf("browser commit didn't follow the native Git commit: %s", branch)
	}
	stable := runGit(t, otherClone, "rev-parse", "HEAD")

	restarted := fixtureServer(t, storage, p)
	if current := runGit(t, base, "ls-remote", remoteURL(restarted, "owner", false), "refs/heads/main"); !strings.HasPrefix(current, stable) {
		t.Fatal("branch tip changed across restart")
	}
	mustRejectGit(t, otherClone, "wrong branch", "push", "origin", "HEAD:refs/heads/unexpected")
	mustRejectGit(t, otherClone, "wrong branch", "push", "origin", "HEAD:refs/tags/unexpected")
	mustRejectGit(t, otherClone, "cannot delete the project branch", "push", "origin", ":main")
	mustRejectGit(t, otherClone, "forced push prohibited", "push", "--force", "origin", initial+":refs/heads/main")
	newFile(t, otherClone, "race.tex", []byte("push racing an online edit"))
	runGit(t, otherClone, "add", ".")
	runGit(t, otherClone, "commit", "-m", "race fixture")
	aborted := runGit(t, otherClone, "rev-parse", "HEAD")
	p.mu.Lock()
	p.forceRace = true
	p.mu.Unlock()
	mustRejectGit(t, otherClone, "project changed; pull before pushing", "push", "origin", "main")
	p.mu.Lock()
	state, files := p.snapshot.State, p.snapshot.Files
	p.mu.Unlock()
	if state.Head != stable {
		t.Fatal("ref changed despite an aborted concurrent push")
	}
	for _, f := range files {
		if f.Path == "race.tex" {
			t.Fatal("failed push updated the live tree")
		}
	}
	if out, err := callGit(ownerClone, "fetch", "origin", aborted); err == nil {
		t.Fatalf("fetched a rejected commit: %s", out)
	}
	runGit(t, otherClone, "pull", "--rebase")
	runGit(t, otherClone, "push", "origin", "main")
	matchFile(t, otherClone, "concurrent.tex", []byte("edited in the browser"))

	viewerClone := filepath.Join(base, "viewer")
	runGit(t, base, "clone", remoteURL(server, "viewer", false), viewerClone)
	newFile(t, viewerClone, "blocked.tex", []byte("viewer"))
	runGit(t, viewerClone, "add", ".")
	runGit(t, viewerClone, "commit", "-m", "viewer cannot push")
	mustRejectGit(t, viewerClone, "403", "push", "origin", "main")
	mustRejectGit(t, base, "not found", "ls-remote", remoteURL(server, "outsider", false))
	mustRejectGit(t, base, "authentication failed", "ls-remote", remoteURL(server, "wrong", false))
}

func TestNativeLegacyMasterAndRefusesNonFiles(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("native Git client is unavailable")
	}
	p := &fixtureProject{snapshot: Snapshot{Revision: 1, State: State{Branch: "master"}, Files: []File{{Path: "main.tex", Content: []byte("legacy")}}}}
	server := fixtureServer(t, t.TempDir(), p)
	base := t.TempDir()
	repo := filepath.Join(base, "native")
	runGit(t, base, "clone", remoteURL(server, "owner", false), repo)
	if branch := runGit(t, repo, "branch", "--show-current"); branch != "master" {
		t.Fatalf("legacy project cloned %s", branch)
	}
	if err := os.Symlink("main.tex", filepath.Join(repo, "link.tex")); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "add", "link.tex")
	runGit(t, repo, "commit", "-m", "unsupported symlink")
	mustRejectGit(t, repo, "unsupported git file mode", "push", "origin", "master")
	p.mu.Lock()
	files := p.snapshot.Files
	p.mu.Unlock()
	if len(files) != 1 || files[0].Path != "main.tex" {
		t.Fatal("invalid push changed the project")
	}
}

func remoteURL(server *httptest.Server, user string, gitSuffix bool) string {
	suffix := ""
	if gitSuffix {
		suffix = ".git"
	}
	return strings.Replace(server.URL, "http://", "http://git:fixture-"+user+"@", 1) + "/git/" + testProject + suffix
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := callGit(dir, args...)
	if err != nil {
		t.Fatalf("git %s: %v\n%s", args[0], err, out)
	}
	return out
}

func mustRejectGit(t *testing.T, dir, reason string, args ...string) {
	t.Helper()
	out, err := callGit(dir, args...)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || !strings.Contains(strings.ToLower(out), reason) {
		t.Fatalf("git %s should reject with %q; got %v, %s", args[0], reason, err, out)
	}
}

func callGit(dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	global := []string{"-c", "user.name=Native Git", "-c", "user.email=native@example.test", "-c", "credential.helper=", "-c", "commit.gpgsign=false"}
	command := exec.CommandContext(ctx, "git", append(global, args...)...)
	command.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "LC_ALL=C")
	command.Dir = dir
	raw, err := command.CombinedOutput()
	return strings.TrimSpace(string(raw)), err
}

func newFile(t *testing.T, dir, name string, data []byte) {
	t.Helper()
	filename := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(filename), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func matchFile(t *testing.T, dir, name string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("content of %s = %q, want %q", name, got, want)
	}
}

func TestInitialCloneReplaysLabeledHistory(t *testing.T) {
	baseTime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	project := &fixtureProject{
		snapshot: Snapshot{
			State:    State{Branch: "main"},
			Revision: 5,
			Files:    []File{{Path: "main.tex", Content: []byte("v5 latest")}},
			History: []HistoryCommit{
				{
					Revision: 4, Label: "Submitted draft",
					Files:   []File{{Path: "main.tex", Content: []byte("v4 submitted")}},
					Updated: baseTime.Add(2 * time.Hour), AuthorName: "Alice", AuthorEmail: "alice@example.test",
				},
				{
					Revision: 2, Label: "First outline",
					Files:   []File{{Path: "main.tex", Content: []byte("v2 outline")}},
					Updated: baseTime, AuthorName: "Alice", AuthorEmail: "alice@example.test",
				},
			},
			Updated: baseTime.Add(4 * time.Hour), AuthorName: "Bob", AuthorEmail: "bob@example.test",
		},
	}
	storage := filepath.Join(t.TempDir(), "git-objects")
	svc, err := New(storage, func(context.Context, string) (string, error) { return "owner", nil }, project)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := svc.open(t.Context(), testProject, "owner", false)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.objects.Close()

	var messages []string
	cur := plumbing.NewHash(repo.state.Head)
	for !cur.IsZero() {
		commit, err := object.GetCommit(repo.objects, cur)
		if err != nil {
			t.Fatal(err)
		}
		messages = append(messages, commit.Message)
		if len(commit.ParentHashes) == 0 {
			break
		}
		cur = commit.ParentHashes[0]
	}
	want := []string{"Update from Syntrofic TeX\n", "Label: Submitted draft\n", "Label: First outline\n"}
	if len(messages) != len(want) {
		t.Fatalf("commit chain len = %d (%v), want %d (%v)", len(messages), messages, len(want), want)
	}
	for i := range want {
		if messages[i] != want[i] {
			t.Fatalf("commit[%d].Message = %q, want %q", i, messages[i], want[i])
		}
	}
}
