package remotesync

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	git "github.com/go-git/go-git/v6"
	gitconfig "github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/client"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/transport"
	githttp "github.com/go-git/go-git/v6/plumbing/transport/http"
	"github.com/syntrofic/syntrofic-tex/backend/internal/gitbridge"
)

const maxRemoteGitTransferBytes = 256 << 20

type boundedBody struct {
	io.ReadCloser
	remaining int64
}

func (b *boundedBody) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		var probe [1]byte
		n, err := b.ReadCloser.Read(probe[:])
		if n > 0 {
			return 0, errors.New("remote Git stream exceeded size limit")
		}
		return 0, err
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.ReadCloser.Read(p)
	b.remaining -= int64(n)
	return n, err
}

type boundedTransport struct {
	base http.RoundTripper
}

func (t boundedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rt := t.base
	if rt == nil {
		rt = http.DefaultTransport
	}
	resp, err := rt.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	if resp.ContentLength > maxRemoteGitTransferBytes {
		_ = resp.Body.Close()
		return nil, errors.New("remote Git response too large")
	}
	resp.Body = &boundedBody{ReadCloser: resp.Body, remaining: maxRemoteGitTransferBytes}
	return resp, nil
}

type remoteGit struct {
	repo   *git.Repository
	remote *git.Remote
	opts   []client.Option
	path   string
}

func (s *Service) openRepo(ctx context.Context, p *provider, creds credential, repo string) (*remoteGit, func(), error) {
	if !validRepository(repo) {
		return nil, nil, gitbridge.ErrInvalid
	}
	location := p.web.JoinPath(repo + ".git").String()
	unlock, err := s.lock(ctx, p.name, repo)
	if err != nil {
		return nil, nil, err
	}
	digest := sha256.Sum256([]byte(location))
	path := filepath.Join(s.cache, p.name, hex.EncodeToString(digest[:]))
	_, existedBefore := os.Stat(path)
	if err := os.MkdirAll(path, 0700); err != nil {
		unlock()
		return nil, nil, err
	}
	local, err := git.PlainOpen(path)
	if errors.Is(err, git.ErrRepositoryNotExists) {
		local, err = git.PlainInit(path, true)
	}
	if err != nil {
		if errors.Is(existedBefore, os.ErrNotExist) {
			_ = os.RemoveAll(path)
		}
		unlock()
		return nil, nil, err
	}
	login := creds.Login
	switch p.name {
	case GitHub:
		login = "x-access-token"
	case GitLab:
		login = "oauth2"
	}
	var baseTransport http.RoundTripper
	if baseClient := s.client(p); baseClient != nil {
		baseTransport = baseClient.Transport
	}
	transportClient := &http.Client{
		Timeout:       90 * time.Second,
		Transport:     boundedTransport{base: baseTransport},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	result := &remoteGit{
		repo:   local,
		remote: git.NewRemote(local.Storer, &gitconfig.RemoteConfig{Name: "origin", URLs: []string{location}}),
		opts:   []client.Option{client.WithHTTPClient(transportClient), client.WithHTTPAuth(&githttp.BasicAuth{Username: login, Password: creds.Token.AccessToken})},
		path:   path,
	}
	return result, func() {
		if closer, ok := local.Storer.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
		unlock()
	}, nil
}

func branchRef(branch string) (plumbing.ReferenceName, error) {
	name := plumbing.NewBranchReferenceName(branch)
	if branch == "" || len(branch) > 255 || strings.HasPrefix(branch, "-") || name.Validate() != nil {
		return "", gitbridge.ErrInvalid
	}
	return name, nil
}

func (r *remoteGit) fetch(ctx context.Context, branch string) (plumbing.Hash, error) {
	remote, err := branchRef(branch)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	local := plumbing.ReferenceName("refs/remotes/origin/" + branch)
	ref := gitconfig.RefSpec("+" + remote.String() + ":" + local.String())
	err = r.remote.FetchContext(ctx, &git.FetchOptions{RefSpecs: []gitconfig.RefSpec{ref}, Tags: plumbing.NoTags, ClientOptions: r.opts})
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		if errors.Is(err, transport.ErrAuthenticationRequired) {
			return plumbing.ZeroHash, errUnauthenticated
		}
		if errors.Is(err, transport.ErrAuthorizationFailed) {
			return plumbing.ZeroHash, gitbridge.ErrForbidden
		}
		if errors.Is(err, transport.ErrRepositoryNotFound) || errors.Is(err, git.ErrRemoteRefNotFound) {
			return plumbing.ZeroHash, errRemoteNotFound
		}
		return plumbing.ZeroHash, errRemoteUnavailable
	}
	out, err := r.repo.Storer.Reference(local)
	if err != nil {
		return plumbing.ZeroHash, errRemoteNotFound
	}
	return out.Hash(), nil
}

func (r *remoteGit) push(ctx context.Context, branch string, head, base plumbing.Hash) error {
	ref, err := branchRef(branch)
	if err != nil {
		return err
	}
	const candidate plumbing.ReferenceName = "refs/heads/syntrofic-candidate"
	if err := r.repo.Storer.SetReference(plumbing.NewHashReference(candidate, head)); err != nil {
		return err
	}
	defer r.repo.Storer.RemoveReference(candidate)
	opts := &git.PushOptions{RefSpecs: []gitconfig.RefSpec{gitconfig.RefSpec(candidate.String() + ":" + ref.String())}, ClientOptions: r.opts}
	if !base.IsZero() {
		opts.RequireRemoteRefs = []gitconfig.RefSpec{gitconfig.RefSpec(base.String() + ":" + ref.String())}
	}
	if err := r.remote.PushContext(ctx, opts); err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		if errors.Is(err, transport.ErrAuthenticationRequired) {
			return errUnauthenticated
		}
		if errors.Is(err, transport.ErrAuthorizationFailed) {
			return gitbridge.ErrForbidden
		}
		return gitbridge.ErrConflict
	}
	return nil
}

func (r *remoteGit) files(hash plumbing.Hash) ([]gitbridge.File, error) {
	return gitbridge.ReadCommitFiles(r.repo.Storer, hash)
}

func (r *remoteGit) create(files []gitbridge.File, parent plumbing.Hash, snapshot gitbridge.Snapshot, message string) (plumbing.Hash, error) {
	if !validMessage(message) {
		return plumbing.ZeroHash, gitbridge.ErrInvalid
	}
	var parents []plumbing.Hash
	if !parent.IsZero() {
		parents = []plumbing.Hash{parent}
	}
	return r.createWithParents(files, parents, snapshot, message)
}

func (r *remoteGit) createWithParents(files []gitbridge.File, parents []plumbing.Hash, snapshot gitbridge.Snapshot, message string) (plumbing.Hash, error) {
	replace := strings.NewReplacer("\r", "", "\n", "", "<", "", ">", "", "\x00", "")
	name, email := replace.Replace(snapshot.AuthorName), replace.Replace(snapshot.AuthorEmail)
	if name == "" {
		name = "Syntrofic TeX"
	}
	if email == "" {
		email = "syntrofic-tex@localhost"
	}
	return gitbridge.WriteCommit(r.repo.Storer, files, parents, object.Signature{Name: name, Email: email, When: time.Now().UTC()}, message)
}

func validMessage(message string) bool {
	return strings.TrimSpace(message) != "" && len(message) <= 16384 && !strings.ContainsRune(message, 0)
}

func (r *remoteGit) isAncestor(base, head plumbing.Hash) (bool, error) {
	if base == head {
		return true, nil
	}
	if base.IsZero() {
		return false, nil
	}
	old, err := r.repo.CommitObject(base)
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	next, err := r.repo.CommitObject(head)
	if err != nil {
		return false, err
	}
	return old.IsAncestor(next)
}

type gitCommit struct {
	Message string `json:"message"`
	Author  struct {
		Name  string `json:"name"`
		Email string `json:"email"`
		Date  string `json:"date"`
	} `json:"author"`
	SHA string `json:"sha"`
}

func (r *remoteGit) changes(base, head plumbing.Hash) ([]gitCommit, error) {
	result := []gitCommit{}
	if base == head {
		return result, nil
	}
	current, err := r.repo.CommitObject(head)
	if err != nil {
		return nil, err
	}
	iter := object.NewCommitPreorderIter(current, nil, []plumbing.Hash{base})
	defer iter.Close()
	for range 100 {
		commit, err := iter.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		item := gitCommit{Message: strings.TrimSpace(commit.Message), SHA: commit.Hash.String()}
		item.Author.Name, item.Author.Email, item.Author.Date = commit.Author.Name, commit.Author.Email, commit.Author.When.Format(time.RFC3339)
		result = append(result, item)
	}
	slices.Reverse(result)
	return result, nil
}

func (r *remoteGit) deleteBranch(ctx context.Context, branch string, head plumbing.Hash) {
	ref, err := branchRef(branch)
	if err != nil {
		return
	}
	_ = r.remote.PushContext(ctx, &git.PushOptions{RefSpecs: []gitconfig.RefSpec{gitconfig.RefSpec(":" + ref.String())},
		RequireRemoteRefs: []gitconfig.RefSpec{gitconfig.RefSpec(head.String() + ":" + ref.String())}, ClientOptions: r.opts})
}

func zipProject(files []gitbridge.File) (*bytes.Reader, int64, error) {
	var data bytes.Buffer
	archive := zip.NewWriter(&data)
	for _, file := range files {
		writer, err := archive.Create(file.Path)
		if err != nil {
			return nil, 0, err
		}
		if _, err := writer.Write(file.Content); err != nil {
			return nil, 0, err
		}
		if data.Len() > 50<<20 {
			return nil, 0, gitbridge.ErrInvalid
		}
	}
	if err := archive.Close(); err != nil {
		return nil, 0, err
	}
	return bytes.NewReader(data.Bytes()), int64(data.Len()), nil
}
