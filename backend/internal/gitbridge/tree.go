package gitbridge

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/storer"
)

const (
	maxFileBytes   = 50 << 20
	maxTreeBytes   = 512 << 20
	maxTreeEntries = 2000
	maxTreeDepth   = 128
)

type treeBuilder struct {
	dirs  map[string]*treeBuilder
	files map[string]object.TreeEntry
}

func writeTree(store storer.EncodedObjectStorer, files []File, modes map[string]filemode.FileMode) (plumbing.Hash, error) {
	root := newTreeBuilder()
	for _, file := range files {
		parts := strings.Split(file.Path, "/")
		if !validPath(parts) || len(file.Content) > maxFileBytes {
			return plumbing.ZeroHash, ErrInvalid
		}
		dir := root
		for _, part := range parts[:len(parts)-1] {
			if _, exists := dir.files[part]; exists {
				return plumbing.ZeroHash, ErrInvalid
			}
			if dir.dirs[part] == nil {
				dir.dirs[part] = newTreeBuilder()
			}
			dir = dir.dirs[part]
		}
		basename := parts[len(parts)-1]
		if _, exists := dir.files[basename]; exists || dir.dirs[basename] != nil {
			return plumbing.ZeroHash, ErrInvalid
		}
		blob := store.NewEncodedObject()
		blob.SetType(plumbing.BlobObject)
		blob.SetSize(int64(len(file.Content)))
		writer, err := blob.Writer()
		if err != nil {
			return plumbing.ZeroHash, err
		}
		_, err = writer.Write(file.Content)
		if err := errors.Join(err, writer.Close()); err != nil {
			return plumbing.ZeroHash, err
		}
		hash, err := store.SetEncodedObject(blob)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		mode := modes[file.Path]
		if !regularFile(mode) {
			mode = filemode.Regular
		}
		dir.files[basename] = object.TreeEntry{Name: basename, Mode: mode, Hash: hash}
	}
	return root.encode(store)
}

func newTreeBuilder() *treeBuilder {
	return &treeBuilder{dirs: map[string]*treeBuilder{}, files: map[string]object.TreeEntry{}}
}

func (d *treeBuilder) encode(store storer.EncodedObjectStorer) (plumbing.Hash, error) {
	entries := make([]object.TreeEntry, 0, len(d.dirs)+len(d.files))
	for name, dir := range d.dirs {
		hash, err := dir.encode(store)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		entries = append(entries, object.TreeEntry{Name: name, Mode: filemode.Dir, Hash: hash})
	}
	for _, file := range d.files {
		entries = append(entries, file)
	}
	sort.Sort(object.TreeEntrySorter(entries))
	tree := object.Tree{Entries: entries}
	encoded := store.NewEncodedObject()
	if err := tree.Encode(encoded); err != nil {
		return plumbing.ZeroHash, err
	}
	return store.SetEncodedObject(encoded)
}

func regularFile(mode filemode.FileMode) bool {
	return mode == filemode.Regular || mode == filemode.Deprecated || mode == filemode.Executable
}

func validPath(parts []string) bool {
	if len(parts) > maxTreeDepth {
		return false
	}
	for _, part := range parts {
		if !validPathComponent(part) {
			return false
		}
	}
	return true
}

func validPathComponent(name string) bool {
	return name != "" && name != "." && name != ".." && strings.TrimSpace(name) != "" &&
		len(name) <= 255 && utf8.ValidString(name) && len(utf16.Encode([]rune(name))) < 150 &&
		!strings.EqualFold(strings.TrimRight(name, ". "), ".git") && !strings.ContainsAny(name, "/\\") && strings.IndexFunc(name, unicode.IsControl) < 0
}

func walkTree(store storer.EncodedObjectStorer, hash plumbing.Hash, visit func(string, object.TreeEntry) error) error {
	count := 0
	var walk func(plumbing.Hash, string, int) error
	walk = func(hash plumbing.Hash, base string, depth int) error {
		if depth > maxTreeDepth {
			return ErrInvalid
		}
		tree, err := object.GetTree(store, hash)
		if err != nil {
			return err
		}
		for _, entry := range tree.Entries {
			count++
			if count > maxTreeEntries || !validPathComponent(entry.Name) {
				return ErrInvalid
			}
			path := base + entry.Name
			switch {
			case entry.Mode == filemode.Dir:
				err = walk(entry.Hash, path+"/", depth+1)
			case regularFile(entry.Mode):
				err = visit(path, entry)
			default:
				return fmt.Errorf("%w: unsupported Git file mode", ErrInvalid)
			}
			if err != nil {
				return err
			}
		}
		return nil
	}
	return walk(hash, "", 0)
}

func readFiles(store storer.EncodedObjectStorer, commit *object.Commit) ([]File, error) {
	files := []File{}
	seen := map[string]bool{}
	var total int64
	err := walkTree(store, commit.TreeHash, func(path string, entry object.TreeEntry) error {
		if seen[path] {
			return ErrInvalid
		}
		seen[path] = true
		blob, err := object.GetBlob(store, entry.Hash)
		if err != nil {
			return err
		}
		if blob.Size < 0 || blob.Size > maxFileBytes || blob.Size > maxTreeBytes-total {
			return ErrInvalid
		}
		reader, err := blob.Reader()
		if err != nil {
			return err
		}
		content, err := io.ReadAll(io.LimitReader(reader, blob.Size+1))
		if err := errors.Join(err, reader.Close()); err != nil {
			return err
		}
		if int64(len(content)) != blob.Size {
			return ErrInvalid
		}
		total += blob.Size
		files = append(files, File{Path: path, Content: content})
		return nil
	})
	return files, err
}

// ReadCommitFiles reads an immutable Git tree without checking it out.
func ReadCommitFiles(store storer.EncodedObjectStorer, hash plumbing.Hash) ([]File, error) {
	commit, err := object.GetCommit(store, hash)
	if err != nil {
		return nil, err
	}
	return readFiles(store, commit)
}

// WriteCommit stages a repository tree and returns its new immutable commit.
// Existing Git modes are retained on matching paths from the first parent.
func WriteCommit(store storer.EncodedObjectStorer, files []File, parents []plumbing.Hash, author object.Signature, message string) (plumbing.Hash, error) {
	modes := make(map[string]filemode.FileMode)
	if len(parents) > 0 {
		previous, err := object.GetCommit(store, parents[0])
		if err != nil {
			return plumbing.ZeroHash, err
		}
		if err := walkTree(store, previous.TreeHash, func(path string, entry object.TreeEntry) error {
			modes[path] = entry.Mode
			return nil
		}); err != nil {
			return plumbing.ZeroHash, err
		}
	}
	tree, err := writeTree(store, files, modes)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	commit := &object.Commit{Author: author, Committer: author, Message: strings.TrimRight(message, "\n") + "\n", ParentHashes: parents, TreeHash: tree}
	encoded := store.NewEncodedObject()
	if err := commit.Encode(encoded); err != nil {
		return plumbing.ZeroHash, err
	}
	return store.SetEncodedObject(encoded)
}
