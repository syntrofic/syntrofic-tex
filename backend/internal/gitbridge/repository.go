package gitbridge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-git/go-billy/v6/osfs"
	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/cache"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/storage"
	"github.com/go-git/go-git/v6/storage/filesystem"
	"github.com/go-git/go-git/v6/storage/memory"
)

var sha1Hash = regexp.MustCompile(`^[0-9a-f]{40}$`)

type repository struct {
	objects  *filesystem.Storage
	storer   requestStorage
	diskPath string
	state    State
	branch   plumbing.ReferenceName
}

func objectStore(path string) (*filesystem.Storage, error) {
	if err := os.MkdirAll(path, 0700); err != nil {
		return nil, err
	}
	return filesystem.NewStorage(osfs.New(path), cache.NewObjectLRUDefault()), nil
}

// Transports only see the authoritative PostgreSQL HEAD. Git's reference
// updates occur in this request-local map after the PreReceive transaction.
// Disk only persists objects, so a concurrent replica can't roll the ref back.
type requestStorage struct {
	storer.EncodedObjectStorer
	storer.ReferenceStorer
	storer.ShallowStorer
	storer.IndexStorer
	config.ConfigStorer
	storage.ModuleStorer
}

func (s *Service) open(ctx context.Context, project, user string, write bool) (*repository, error) {
	// Check access before creating a directory or reading any Git objects.
	snapshot, err := s.backend.Snapshot(ctx, project, user, write)
	if err != nil {
		return nil, err
	}
	diskPath := filepath.Join(s.root, project)
	objects, err := objectStore(diskPath)
	if err != nil {
		logFailedRepository(project, err)
		return nil, err
	}
	for attempt := 0; attempt < 3; attempt++ {
		state, err := s.mirror(ctx, objects, diskPath, project, user, snapshot)
		if err == nil {
			branch := plumbing.NewBranchReferenceName(state.Branch)
			refs := memory.ReferenceStorage{
				plumbing.HEAD: plumbing.NewSymbolicReference(plumbing.HEAD, branch),
				branch:        plumbing.NewHashReference(branch, plumbing.NewHash(state.Head)),
			}
			return &repository{objects: objects, storer: requestStorage{objects, refs, objects, objects, objects, objects}, diskPath: diskPath, state: state, branch: branch}, nil
		}
		if !errors.Is(err, ErrConflict) {
			objects.Close()
			return nil, err
		}
		snapshot, err = s.backend.Snapshot(ctx, project, user, write)
		if err != nil {
			objects.Close()
			return nil, err
		}
	}
	objects.Close()
	return nil, ErrConflict
}

func (s *Service) mirror(ctx context.Context, objects *filesystem.Storage, diskPath, project, user string, snapshot Snapshot) (State, error) {
	previous := snapshot.State
	next := previous
	if previous.Revision < 0 || snapshot.Revision <= 0 || previous.Revision > snapshot.Revision {
		return State{}, errors.New("invalid project Git revision")
	}
	switch previous.Branch {
	case "":
		next.Branch = "main"
	case "main", "master":
	default:
		return State{}, errors.New("invalid project Git branch")
	}
	var parent *object.Commit
	if previous.Head != "" {
		if !sha1Hash.MatchString(previous.Head) {
			return State{}, errors.New("invalid project Git commit")
		}
		var err error
		parent, err = object.GetCommit(objects, plumbing.NewHash(previous.Head))
		if err != nil {
			logFailedRepository(project, err)
			return State{}, errors.New("missing stored project Git commit")
		}
		if previous.Revision == snapshot.Revision {
			return next, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return State{}, err
	}
	modes := map[string]filemode.FileMode{}
	if parent != nil {
		if err := walkTree(objects, parent.TreeHash, func(path string, e object.TreeEntry) error { modes[path] = e.Mode; return nil }); err != nil {
			return State{}, err
		}
	}
	durable := &durableObjects{EncodedObjectStorer: objects, root: diskPath, hashes: map[plumbing.Hash]bool{}}
	if parent == nil && len(snapshot.History) > 0 {
		history := slices.Clone(snapshot.History)
		slices.SortFunc(history, func(a, b HistoryCommit) int {
			if a.Revision < b.Revision {
				return -1
			}
			if a.Revision > b.Revision {
				return 1
			}
			return 0
		})
		for _, entry := range history {
			if entry.Revision <= 0 || entry.Revision >= snapshot.Revision {
				continue
			}
			entryTree, err := writeTree(durable, entry.Files, modes)
			if err != nil {
				return State{}, err
			}
			if parent != nil && parent.TreeHash == entryTree {
				continue
			}
			author := commitSignature(entry.AuthorName, entry.AuthorEmail, entry.Updated)
			commit := &object.Commit{
				Author: author, Committer: author,
				Message:  labelCommitMessage(entry.Label, parent == nil),
				TreeHash: entryTree,
			}
			if parent != nil {
				commit.ParentHashes = []plumbing.Hash{parent.Hash}
			}
			encoded := objects.NewEncodedObject()
			if err := commit.Encode(encoded); err != nil {
				return State{}, err
			}
			head, err := durable.SetEncodedObject(encoded)
			if err != nil {
				return State{}, err
			}
			commit.Hash = head
			parent = commit
			next.Head = head.String()
		}
	}
	tree, err := writeTree(durable, snapshot.Files, modes)
	if err != nil {
		return State{}, err
	}
	if parent == nil || parent.TreeHash != tree {
		author := snapshotSignature(snapshot)
		commit := &object.Commit{Author: author, Committer: author, Message: "Update from Syntrofic TeX\n", TreeHash: tree}
		if parent == nil {
			commit.Message = "Initial commit\n"
		} else {
			commit.ParentHashes = []plumbing.Hash{parent.Hash}
		}
		encoded := objects.NewEncodedObject()
		if err := commit.Encode(encoded); err != nil {
			return State{}, err
		}
		head, err := durable.SetEncodedObject(encoded)
		if err != nil {
			return State{}, err
		}
		next.Head = head.String()
	}
	next.Revision = snapshot.Revision
	if err := durable.sync(); err != nil {
		return State{}, err
	}
	if err := s.backend.RecordHead(ctx, project, user, previous, next); err != nil {
		return State{}, err
	}
	return next, nil
}

func snapshotSignature(snapshot Snapshot) object.Signature {
	return commitSignature(snapshot.AuthorName, snapshot.AuthorEmail, snapshot.Updated)
}

func labelCommitMessage(label string, initial bool) string {
	clean := strings.TrimSpace(strings.Map(func(r rune) rune {
		if strings.ContainsRune("\x00\r\n", r) {
			return ' '
		}
		return r
	}, label))
	if clean != "" {
		return "Label: " + clean + "\n"
	}
	if initial {
		return "Initial commit\n"
	}
	return "Update from Syntrofic TeX\n"
}

func commitSignature(authorName, authorEmail string, updated time.Time) object.Signature {
	clean := func(raw string) string {
		return strings.TrimSpace(strings.Map(func(r rune) rune {
			if strings.ContainsRune("\x00\r\n<>", r) {
				return -1
			}
			return r
		}, raw))
	}
	name, email, at := clean(authorName), clean(authorEmail), updated.UTC()
	if name == "" {
		name = "Syntrofic TeX"
	}
	if email == "" {
		email = "syntrofic-tex@localhost"
	}
	if at.IsZero() {
		at = time.Unix(0, 0).UTC()
	}
	return object.Signature{Name: name, Email: email, When: at}
}

func (s *Service) quarantine(project string) (*filesystem.Storage, func(), error) {
	path, err := os.MkdirTemp(s.root, ".incoming-"+project+"-")
	if err != nil {
		return nil, nil, err
	}
	objects, err := objectStore(path)
	if err != nil {
		_ = os.Remove(path)
		return nil, nil, err
	}
	return objects, func() {
		_ = objects.Close()
		if err := os.RemoveAll(path); err != nil {
			logFailedRepository(project, fmt.Errorf("remove Git quarantine: %w", err))
		}
	}, nil
}
