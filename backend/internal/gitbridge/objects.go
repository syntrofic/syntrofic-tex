package gitbridge

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/revlist"
	"github.com/go-git/go-git/v6/plumbing/storer"
)

// Git readers can ask for an object ID directly. Only objects reachable from
// the committed branch are visible, including while a push's database commit
// fails or another server process is preparing a snapshot.
type publishedObjects struct {
	storer.EncodedObjectStorer
	head    plumbing.Hash
	once    sync.Once
	visible map[plumbing.Hash]bool
	err     error
}

func (s *publishedObjects) check(hash plumbing.Hash) error {
	if hash == s.head {
		return nil
	}
	s.once.Do(func() {
		all, err := revlist.Objects(s.EncodedObjectStorer, []plumbing.Hash{s.head}, nil)
		if err != nil {
			s.err = err
			return
		}
		s.visible = make(map[plumbing.Hash]bool, len(all))
		for _, object := range all {
			s.visible[object] = true
		}
	})
	if s.err != nil {
		return s.err
	}
	if !s.visible[hash] {
		return plumbing.ErrObjectNotFound
	}
	return nil
}

func (s *publishedObjects) EncodedObject(kind plumbing.ObjectType, hash plumbing.Hash) (plumbing.EncodedObject, error) {
	if err := s.check(hash); err != nil {
		return nil, err
	}
	return s.EncodedObjectStorer.EncodedObject(kind, hash)
}

func (s *publishedObjects) EncodedObjectType(hash plumbing.Hash) (plumbing.ObjectType, error) {
	if err := s.check(hash); err != nil {
		return plumbing.InvalidObject, err
	}
	return storer.EncodedObjectType(s.EncodedObjectStorer, hash)
}

func (s *publishedObjects) EncodedObjectSize(hash plumbing.Hash) (int64, error) {
	if err := s.check(hash); err != nil {
		return 0, err
	}
	return s.EncodedObjectStorer.EncodedObjectSize(hash)
}

func (s *publishedObjects) HasEncodedObject(hash plumbing.Hash) error {
	if err := s.check(hash); err != nil {
		return err
	}
	return s.EncodedObjectStorer.HasEncodedObject(hash)
}

// durableObjects tracks loose objects created during one branch advancement.
// Their data and enclosing directories are synced before the database stores
// a reference, so restart or power loss cannot leave it pointing at pending writes.
type durableObjects struct {
	storer.EncodedObjectStorer
	root    string
	hashes  map[plumbing.Hash]bool
	created []plumbing.Hash
}

func (s *durableObjects) SetEncodedObject(obj plumbing.EncodedObject) (plumbing.Hash, error) {
	hash, err := s.EncodedObjectStorer.SetEncodedObject(obj)
	if err == nil {
		s.hashes[hash] = true
		s.created = append(s.created, hash)
	}
	return hash, err
}

func (s *durableObjects) removeCreated() {
	objects := filepath.Join(s.root, "objects")
	for _, hash := range s.created {
		hex := hash.String()
		_ = os.Remove(filepath.Join(objects, hex[:2], hex[2:]))
	}
}

func (s *durableObjects) sync() error {
	if len(s.hashes) == 0 {
		return nil
	}
	objects := filepath.Join(s.root, "objects")
	shards := map[string]bool{}
	for hash := range s.hashes {
		hex := hash.String()
		dir := filepath.Join(objects, hex[:2])
		if err := syncPath(filepath.Join(dir, hex[2:])); err != nil {
			return err
		}
		shards[dir] = true
	}
	for dir := range shards {
		if err := syncPath(dir); err != nil {
			return err
		}
	}
	for _, dir := range []string{objects, s.root, filepath.Dir(s.root)} {
		if err := syncPath(dir); err != nil {
			return err
		}
	}
	return nil
}

func syncPath(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(file.Sync(), file.Close())
}

func (s *durableObjects) syncPossiblyStaged(hash plumbing.Hash) error {
	hex := hash.String()
	path := filepath.Join(s.root, "objects", hex[:2], hex[2:])
	_, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} // Object already belongs to an on-disk pack.
	if err != nil {
		return err
	}
	s.hashes[hash] = true
	return nil
}
