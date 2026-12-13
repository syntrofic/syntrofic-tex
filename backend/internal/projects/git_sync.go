package projects

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
	"github.com/syntrofic/syntrofic-tex/backend/internal/gitbridge"
)

var gitHash = regexp.MustCompile(`^[0-9a-f]{40}$`)

type GitProjectBackend struct {
	service                 *Service
	replaceDocument         func(context.Context, *sql.Tx, string, string, string, string) (UploadedDocument, error)
	enforceGitBridgeFeature bool
}

func (s *Service) GitProjectBackend(replaceDocument func(context.Context, *sql.Tx, string, string, string, string) (UploadedDocument, error)) *GitProjectBackend {
	return &GitProjectBackend{service: s, replaceDocument: replaceDocument}
}

func (s *Service) GitBridgeBackend(replaceDocument func(context.Context, *sql.Tx, string, string, string, string) (UploadedDocument, error)) *GitProjectBackend {
	return &GitProjectBackend{service: s, replaceDocument: replaceDocument, enforceGitBridgeFeature: true}
}

var _ gitbridge.Backend = (*GitProjectBackend)(nil)

func (b *GitProjectBackend) Snapshot(ctx context.Context, projectID, userID string, write bool) (gitbridge.Snapshot, error) {
	tx, err := b.service.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return gitbridge.Snapshot{}, err
	}
	defer tx.Rollback()
	record, err := readRecord(ctx, tx, userID, projectID)
	if err != nil {
		return gitbridge.Snapshot{}, gitProjectError(err)
	}
	if record.legacyMember || (write && !editorRole(record.role)) {
		return gitbridge.Snapshot{}, gitbridge.ErrForbidden
	}
	features, err := accountfeatures.ForProject(ctx, tx, projectID, accountfeatures.DefaultCompileTimeout)
	if err != nil {
		return gitbridge.Snapshot{}, gitProjectError(err)
	}
	if b.enforceGitBridgeFeature && !features.GitBridge {
		return gitbridge.Snapshot{}, gitbridge.ErrForbidden
	}
	out := gitbridge.Snapshot{Revision: record.revision}
	out.State, err = readGitHead(ctx, tx, projectID)
	if err != nil {
		return gitbridge.Snapshot{}, err
	}
	var first, last string
	if err := tx.QueryRowContext(ctx, `
		SELECT p.last_updated, coalesce(a.first_name, o.first_name), coalesce(a.last_name, o.last_name),
		       coalesce(a.email, o.email)
		  FROM syntrofic_tex.projects p JOIN syntrofic_tex.users o ON o.id = p.owner_id
		  LEFT JOIN syntrofic_tex.users a ON a.id = p.last_updated_by
		 WHERE p.id = $1`, projectID).Scan(&out.Updated, &first, &last, &out.AuthorEmail); err != nil {
		return gitbridge.Snapshot{}, err
	}
	out.AuthorName = strings.TrimSpace(first + " " + last)
	rootID, children, err := readEntries(ctx, tx, projectID, readEntriesFull)
	if err != nil {
		return gitbridge.Snapshot{}, err
	}
	var historySnapshots []rawHistorySnapshot
	if out.State.Head == "" && out.Revision > 1 {
		historySnapshots, err = readGitHistorySnapshots(ctx, tx, projectID, out.Revision, features.Versioning)
		if err != nil {
			return gitbridge.Snapshot{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return gitbridge.Snapshot{}, err
	}
	entries := walkEntries(rootID, children)
	out.Files = make([]gitbridge.File, 0, len(entries))
	remaining := maxArchiveUncompressedBytes
	for _, file := range entries {
		content := []byte(file.body)
		if file.kind == "file" {
			content, err = b.service.attachmentBytes(ctx, file.entry)
			if err != nil {
				return gitbridge.Snapshot{}, err
			}
		}
		if len(content) > remaining {
			return gitbridge.Snapshot{}, gitbridge.ErrInvalid
		}
		remaining -= len(content)
		out.Files = append(out.Files, gitbridge.File{Path: file.path, Content: content})
	}
	if len(historySnapshots) > 0 {
		out.History = make([]gitbridge.HistoryCommit, 0, len(historySnapshots))
		for _, snap := range historySnapshots {
			files := make([]gitbridge.File, 0, len(snap.entries))
			skipped := false
			for _, item := range snap.entries {
				data := []byte(item.body)
				if item.kind == "file" {
					data, err = b.service.ResolveHistoricalAttachment(ctx, item.asset, item.gitHash, item.imageObject, item.content)
					if err != nil {
						skipped = true
						break
					}
				}
				if len(data) > remaining {
					skipped = true
					break
				}
				remaining -= len(data)
				files = append(files, gitbridge.File{Path: item.path, Content: data})
			}
			if skipped {
				break
			}
			out.History = append(out.History, gitbridge.HistoryCommit{
				Revision:    snap.version,
				Label:       snap.label,
				Files:       files,
				Updated:     snap.updated,
				AuthorName:  snap.authorName,
				AuthorEmail: snap.authorEmail,
			})
		}
	}
	return out, nil
}

type rawHistoryEntry struct {
	path        string
	kind        string
	body        string
	asset       string
	gitHash     string
	imageObject string
	content     []byte
}

type rawHistorySnapshot struct {
	version     int64
	label       string
	updated     time.Time
	authorName  string
	authorEmail string
	entries     []rawHistoryEntry
}

func readGitHistorySnapshots(ctx context.Context, tx *sql.Tx, projectID string, beforeRevision int64, fullVersioning bool) ([]rawHistorySnapshot, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT ON (l.version)
		       l.version, l.comment, r.changed_at,
		       coalesce(u.first_name, ''), coalesce(u.last_name, ''), coalesce(u.email, '')
		  FROM syntrofic_tex.history_labels l
		  JOIN syntrofic_tex.history_revisions r ON (r.project_id, r.version) = (l.project_id, l.version)
		  LEFT JOIN syntrofic_tex.users u ON u.id = l.user_id
		 WHERE l.project_id = $1 AND l.version > 0 AND l.version < $2
		   AND ($3::boolean OR r.changed_at >= CURRENT_TIMESTAMP - interval '24 hours')
		 ORDER BY l.version ASC, l.created_at ASC, l.id ASC
		 LIMIT 50`, projectID, beforeRevision, fullVersioning)
	if err != nil {
		return nil, err
	}
	var snaps []rawHistorySnapshot
	for rows.Next() {
		var snap rawHistorySnapshot
		var first, last string
		if err := rows.Scan(&snap.version, &snap.label, &snap.updated, &first, &last, &snap.authorEmail); err != nil {
			_ = rows.Close()
			return nil, err
		}
		snap.authorName = strings.TrimSpace(first + " " + last)
		snaps = append(snaps, snap)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	for i := range snaps {
		entryRows, err := tx.QueryContext(ctx, `
			WITH RECURSIVE active AS (
			    SELECT entry_id, parent_id, kind, name, body, asset, git_hash, image_object_id, content
			      FROM syntrofic_tex.history_entries
			     WHERE project_id = $1 AND since_version <= $2 AND (until_version IS NULL OR until_version > $2)
			), tree AS (
			    SELECT active.*, ''::text AS pathname FROM active WHERE parent_id IS NULL
			    UNION ALL
			    SELECT child.*, CASE WHEN tree.pathname = '' THEN child.name ELSE tree.pathname || '/' || child.name END
			      FROM tree JOIN active child ON child.parent_id = tree.entry_id
			)
			SELECT pathname, kind, coalesce(body, ''), coalesce(asset, ''), coalesce(git_hash, ''),
			       coalesce(image_object_id, ''), CASE WHEN kind = 'file' THEN content ELSE NULL END
			  FROM tree
			 WHERE kind IN ('doc', 'file') AND pathname <> ''
			 ORDER BY pathname`, projectID, snaps[i].version)
		if err != nil {
			return nil, err
		}
		for entryRows.Next() {
			var item rawHistoryEntry
			if err := entryRows.Scan(&item.path, &item.kind, &item.body, &item.asset, &item.gitHash, &item.imageObject, &item.content); err != nil {
				_ = entryRows.Close()
				return nil, err
			}
			snaps[i].entries = append(snaps[i].entries, item)
		}
		if err := entryRows.Err(); err != nil {
			_ = entryRows.Close()
			return nil, err
		}
		_ = entryRows.Close()
	}
	return snaps, nil
}

func isLegacyMemberTx(ctx context.Context, tx *sql.Tx, projectID, userID string) (bool, error) {
	var legacy bool
	err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM syntrofic_tex.project_legacy_members
			 WHERE project_id = $1 AND user_id = $2
		)`, projectID, userID).Scan(&legacy)
	return legacy, err
}

func (b *GitProjectBackend) RecordHead(ctx context.Context, projectID, userID string, expected, next gitbridge.State) error {
	expected.Branch, next.Branch = gitBranch(expected.Branch), gitBranch(next.Branch)
	if !validGitHead(next.Head) || next.Revision <= 0 || next.Branch != expected.Branch {
		return gitbridge.ErrInvalid
	}
	err := b.service.modify(ctx, userID, projectID, func(string) bool { return true }, func(tx *sql.Tx) error {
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
		if err := tx.QueryRowContext(ctx, `
			SELECT revision FROM syntrofic_tex.projects WHERE id = $1`, projectID).Scan(&revision); err != nil {
			return err
		}
		if current != expected || revision != next.Revision {
			return gitbridge.ErrConflict
		}
		return writeGitHead(ctx, tx, projectID, next)
	})
	return gitProjectError(err)
}

func readGitHead(ctx context.Context, tx *sql.Tx, projectID string) (gitbridge.State, error) {
	var state gitbridge.State
	err := tx.QueryRowContext(ctx, `
		SELECT head, branch, revision FROM syntrofic_tex.git_project_heads WHERE project_id = $1`,
		projectID).Scan(&state.Head, &state.Branch, &state.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return gitbridge.State{Branch: "main"}, nil
	}
	return state, err
}

func writeGitHead(ctx context.Context, tx *sql.Tx, projectID string, head gitbridge.State) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.git_project_heads (project_id, branch, head, revision)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (project_id) DO UPDATE SET branch = excluded.branch, head = excluded.head, revision = excluded.revision`,
		projectID, head.Branch, head.Head, head.Revision)
	return err
}

func gitBranch(name string) string {
	if name == "" {
		return "main"
	}
	return name
}

func validGitHead(head string) bool {
	return gitHash.MatchString(head) && head != strings.Repeat("0", 40)
}

func gitProjectError(err error) error {
	switch {
	case errors.Is(err, ErrNotFound):
		return gitbridge.ErrNotFound
	case errors.Is(err, ErrForbidden):
		return gitbridge.ErrForbidden
	case errors.Is(err, ErrConflict):
		return gitbridge.ErrConflict
	case errors.Is(err, ErrInvalid), errors.Is(err, ErrLimit):
		return gitbridge.ErrInvalid
	default:
		return err
	}
}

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
	var patch treePatch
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
		patch.deleteIDs = append(patch.deleteIDs, entry.id)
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
		patch.entries = append(patch.entries, treeEntryRow{
			id:       folder.ID,
			parentID: parent,
			kind:     "folder",
			name:     folder.Name,
		})
		folders[name] = folder.ID
		appendEvent("reciveNewFolder", parent, folder, userID)
	}
	if len(folders)-1+len(tree.files) > maxProjectEntries {
		return gitbridge.ErrInvalid
	}
	type pendingFileEvent struct {
		eventIndex int
		entryID    string
	}
	var newFiles []pendingFileEvent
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
			patch.entries = append(patch.entries, treeEntryRow{
				id:       entryID,
				parentID: parent,
				kind:     "doc",
				name:     filename,
				hasBody:  true,
				body:     string(file.data),
			})
			appendEvent("reciveNewDoc", parent, Document{ID: entryID, Name: filename}, "git-bridge", userID)
			continue
		}
		entryRow, attRow, image, err := b.service.prepareAttachment(ctx, entryID, parent, filename, file.kind, file.contentType, file.data)
		if image != "" {
			*images = append(*images, image)
		}
		if err != nil {
			return err
		}
		patch.entries = append(patch.entries, entryRow)
		patch.attachments = append(patch.attachments, attRow)
		if image != "" {
			patch.blobs = append(patch.blobs, treeBlobRow{digest: image, size: attRow.byteSize})
		}
		created := File{ID: entryID, Name: filename, Hash: GitBlobHash(file.data)}
		appendEvent("reciveNewFile", parent, created, "git-bridge", nil, userID)
		newFiles = append(newFiles, pendingFileEvent{eventIndex: len(*events) - 1, entryID: entryID})
	}
	createdAt, err := applyTreePatchTx(ctx, tx, projectID, patch)
	if err != nil {
		return err
	}
	for _, pending := range newFiles {
		created := (*events)[pending.eventIndex].args[1].(File)
		created.Created = upstreamTimestamp(createdAt[pending.entryID])
		(*events)[pending.eventIndex].args[1] = created
	}
	return nil
}

// RemoteSyncOwner returns the owner for the same editor access check used by
// the integration panel. The address is only returned to existing editors.
func (b *GitProjectBackend) RemoteSyncOwner(ctx context.Context, projectID, userID string) (owner bool, email string, err error) {
	tx, err := b.service.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return false, "", err
	}
	defer tx.Rollback()
	record, err := readRecord(ctx, tx, userID, projectID)
	if err != nil {
		return false, "", gitProjectError(err)
	}
	if record.legacyMember || !editorRole(record.role) {
		return false, "", gitbridge.ErrForbidden
	}
	if record.role == "owner" {
		return true, "", nil
	}
	err = tx.QueryRowContext(ctx, `SELECT u.email FROM syntrofic_tex.projects p JOIN syntrofic_tex.users u ON u.id=p.owner_id WHERE p.id=$1`, projectID).Scan(&email)
	return false, email, err
}

// SyncTree applies provider changes and calls update in the same transaction.
// A nil file slice performs a sync-state update without changing the tree.
func (b *GitProjectBackend) SyncTree(ctx context.Context, projectID, userID string, expectedRevision int64, files []gitbridge.File, origin string, update func(*sql.Tx, int64) error) error {
	var tree gitTreeMutation
	if files != nil {
		var err error
		tree, err = planGitTree(files)
		if err != nil {
			return err
		}
	}
	s := b.service
	defer s.lockTree(projectID)()
	var stagedImages []string
	var events []gitTreeEvent
	commitStarted := false
	err := s.modify(ctx, userID, projectID, editorRole, func(tx *sql.Tx) error {
		if legacy, err := isLegacyMemberTx(ctx, tx, projectID, userID); err != nil {
			return err
		} else if legacy {
			return ErrForbidden
		}
		var revision int64
		if err := tx.QueryRowContext(ctx, `SELECT revision FROM syntrofic_tex.projects WHERE id=$1`, projectID).Scan(&revision); err != nil {
			return err
		}
		if revision != expectedRevision {
			return gitbridge.ErrConflict
		}
		if files != nil {
			kind, err := json.Marshal(map[string]string{"kind": origin})
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `SELECT set_config('syntrofic_tex.history_origin', $1, true)`, string(kind)); err != nil {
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
		}
		if err := update(tx, revision); err != nil {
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

// ImportRemoteZIP adds the provider link before the new project becomes visible.
func (b *GitProjectBackend) ImportRemoteZIP(ctx context.Context, userID, name string, archive io.ReaderAt, size int64, update func(*sql.Tx, string, int64) error) (string, error) {
	return b.service.importZip(ctx, userID, name+".zip", archive, size, "", update)
}
