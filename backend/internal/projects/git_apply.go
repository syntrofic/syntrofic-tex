package projects

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
	"github.com/syntrofic/syntrofic-tex/backend/internal/gitbridge"
)

type gitSourceFile struct {
	kind, contentType string
	data              []byte
}

type gitTreeMutation struct {
	files   map[string]gitSourceFile
	folders map[string]bool
}

func planGitTree(files []gitbridge.File) (gitTreeMutation, error) {
	if len(files) > maxProjectEntries {
		return gitTreeMutation{}, gitbridge.ErrInvalid
	}
	tree := gitTreeMutation{make(map[string]gitSourceFile, len(files)), map[string]bool{}}
	remaining := maxArchiveUncompressedBytes
	for _, file := range files {
		parts, err := archivePath(file.Path, false)
		if err != nil || strings.Join(parts, "/") != file.Path || len(file.Content) > min(remaining, maxAttachmentBytes) {
			return gitTreeMutation{}, gitbridge.ErrInvalid
		}
		if slices.ContainsFunc(parts, func(part string) bool { return strings.EqualFold(part, ".git") }) {
			return gitTreeMutation{}, gitbridge.ErrInvalid
		}
		if _, exists := tree.files[file.Path]; exists {
			return gitTreeMutation{}, gitbridge.ErrInvalid
		}
		remaining -= len(file.Content)
		kind, contentType := classifyImport(path.Base(file.Path), file.Content)
		tree.files[file.Path] = gitSourceFile{kind, contentType, file.Content}
		for directory := path.Dir(file.Path); directory != "."; directory = path.Dir(directory) {
			tree.folders[directory] = true
		}
	}
	for directory := range tree.folders {
		if _, exists := tree.files[directory]; exists {
			return gitTreeMutation{}, gitbridge.ErrInvalid
		}
	}
	if len(tree.files)+len(tree.folders) > maxProjectEntries {
		return gitTreeMutation{}, gitbridge.ErrInvalid
	}
	return tree, nil
}

type gitTreeEvent struct {
	name string
	args []any
}

func (b *GitProjectBackend) Apply(ctx context.Context, projectID, userID string, push gitbridge.Push) error {
	if !validGitHead(push.Head) || !validGitHead(push.Before.Head) {
		return gitbridge.ErrInvalid
	}
	push.Before.Branch = gitBranch(push.Before.Branch)
	tree, err := planGitTree(push.Files)
	if err != nil {
		return err
	}
	s := b.service
	defer s.lockTree(projectID)()
	var stagedImages []string
	var events []gitTreeEvent
	commitStarted := false
	err = s.modify(ctx, userID, projectID, editorRole, func(tx *sql.Tx) error {
		if legacy, err := isLegacyMemberTx(ctx, tx, projectID, userID); err != nil {
			return err
		} else if legacy {
			return ErrForbidden
		}
		if b.enforceGitBridgeFeature {
			features, err := accountfeatures.ForProject(ctx, tx, projectID, accountfeatures.DefaultCompileTimeout)
			if err != nil {
				return err
			}
			if !features.GitBridge {
				return ErrForbidden
			}
		}
		current, err := readGitHead(ctx, tx, projectID)
		if err != nil {
			return err
		}
		var revision int64
		if err := tx.QueryRowContext(ctx, `SELECT revision FROM syntrofic_tex.projects WHERE id = $1`, projectID).Scan(&revision); err != nil {
			return err
		}
		if current != push.Before || revision != current.Revision {
			return gitbridge.ErrConflict
		}
		if _, err := tx.ExecContext(ctx, `SELECT set_config('syntrofic_tex.history_origin', '{"kind":"git-bridge"}', true)`); err != nil {
			return err
		}
		if err := b.applyTree(ctx, tx, projectID, userID, tree, &stagedImages, &events); err != nil {
			return err
		}
		if len(events) > 0 {
			if err := touchProject(ctx, tx, projectID, userID); err != nil {
				return err
			}
			revision++
		}
		if err := writeGitHead(ctx, tx, projectID, gitbridge.State{Head: push.Head, Branch: current.Branch, Revision: revision}); err != nil {
			return err
		}
		commitStarted = true
		return nil
	})
	if err != nil {
		if !commitStarted {
			s.discardStagedImages(stagedImages)
		}
		return gitProjectError(err)
	}
	for _, event := range events {
		s.publishTree(ctx, projectID, event.name, event.args...)
	}
	return nil
}

func (b *GitProjectBackend) applyTree(ctx context.Context, tx *sql.Tx, projectID, userID string, tree gitTreeMutation, images *[]string, events *[]gitTreeEvent) error {
	rootID, children, err := readEntries(ctx, tx, projectID, readEntriesFull)
	if err != nil {
		return err
	}
	entries := map[string]entry{}
	var index func(string, string)
	index = func(directory, parent string) {
		for _, item := range children[parent] {
			name := path.Join(directory, item.name)
			entries[name] = item
			if item.kind == "folder" {
				index(name, item.id)
			}
		}
	}
	index(".", rootID)
	folders := map[string]string{".": rootID}
	removedFolders := map[string]bool{}
	appendEvent := func(name string, args ...any) {
		*events = append(*events, gitTreeEvent{name, args})
	}
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		entry := entries[name]
		removed := false
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if removedFolders[parent] {
				removed = true
				break
			}
		}
		if removed {
			delete(entries, name)
			continue
		}
		file, exists := tree.files[name]
		if entry.kind == "folder" && !exists {
			folders[name] = entry.id
			continue
		}
		if entry.kind == "doc" && exists && file.kind == "doc" {
			continue
		}
		if entry.kind == "file" && exists && file.kind != "doc" {
			storedFile, err := fileView(entry)
			if err != nil {
				return err
			}
			if storedFile.Hash == GitBlobHash(file.data) {
				continue
			}
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM syntrofic_tex.project_entries WHERE project_id = $1 AND id = $2`, projectID, entry.id); err != nil {
			return err
		}
		delete(entries, name)
		removedFolders[name] = entry.kind == "folder"
		appendEvent("removeEntity", entry.id, "git-bridge")
	}
	for _, name := range slices.Sorted(maps.Keys(tree.folders)) {
		if folders[name] != "" {
			continue
		}
		parent := folders[path.Dir(name)]
		folder := Folder{ID: id(), Name: path.Base(name), Folders: []Folder{}, Docs: []Document{}, Files: []File{}}
		if err := insertEntry(ctx, tx, projectID, folder.ID, parent, "folder", folder.Name, nil, nil); err != nil {
			return err
		}
		folders[name] = folder.ID
		appendEvent("reciveNewFolder", parent, folder, userID)
	}
	if len(folders)-1+len(tree.files) > maxProjectEntries {
		return gitbridge.ErrInvalid
	}
	for _, name := range slices.Sorted(maps.Keys(tree.files)) {
		file := tree.files[name]
		previous, exists := entries[name]
		if exists {
			if previous.kind == "doc" && previous.body != string(file.data) {
				if b.replaceDocument == nil {
					return errors.New("Git project writer has no collaboration adapter")
				}
				updated, err := b.replaceDocument(ctx, tx, projectID, previous.id, userID, string(file.data))
				if err != nil {
					return err
				}
				appendEvent("documentReplaced", updated)
			}
			continue
		}
		entryID, parent, filename := id(), folders[path.Dir(name)], path.Base(name)
		if file.kind == "doc" {
			if err := insertEntry(ctx, tx, projectID, entryID, parent, "doc", filename, string(file.data), nil); err != nil {
				return err
			}
			appendEvent("reciveNewDoc", parent, Document{ID: entryID, Name: filename}, "git-bridge", userID)
			continue
		}
		image, err := b.service.insertImportedAttachment(ctx, tx, projectID, entryID, parent, filename, file.kind, file.contentType, file.data)
		if image != "" {
			*images = append(*images, image)
		}
		if err != nil {
			return err
		}
		var createdAt time.Time
		if err := tx.QueryRowContext(ctx, `
			SELECT created_at FROM syntrofic_tex.project_entries WHERE project_id = $1 AND id = $2`,
			projectID, entryID).Scan(&createdAt); err != nil {
			return err
		}
		created := File{ID: entryID, Name: filename, Hash: GitBlobHash(file.data), Created: upstreamTimestamp(createdAt)}
		appendEvent("reciveNewFile", parent, created, "git-bridge", nil, userID)
	}
	return nil
}
