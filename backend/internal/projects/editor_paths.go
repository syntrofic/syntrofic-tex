package projects

import (
	"context"
	"database/sql"
	"errors"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
)

var ErrTrackingDisabled = errors.New("Track changes is off for this project")

func relativeTreePath(value string) ([]string, error) {
	if len(value) > 4096 || !utf8.ValidString(value) {
		return nil, ErrInvalid
	}
	parts := strings.Split(value, "/")
	if len(parts) > maxImportDepth {
		return nil, ErrInvalid
	}
	for _, part := range parts {
		if !validEntryName(part) {
			return nil, ErrInvalid
		}
	}
	return parts, nil
}

func findPath(ctx context.Context, tx *sql.Tx, projectID, value string) (entry, error) {
	parts, err := relativeTreePath(value)
	if err != nil {
		return entry{}, err
	}
	parent, err := folderID(ctx, tx, projectID, "")
	if err != nil {
		return entry{}, err
	}
	for i, part := range parts {
		child, err := lookupUploadChild(ctx, tx, projectID, parent, part)
		if err != nil {
			return entry{}, err
		}
		if child.id == "" {
			return entry{}, ErrNotFound
		}
		if i == len(parts)-1 {
			return child, nil
		}
		if child.kind != "folder" {
			return entry{}, ErrNotFound
		}
		parent = child.id
	}
	return entry{}, ErrInvalid
}

func (s *Service) ReadTextAtPath(ctx context.Context, userID, projectID, value string) (string, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if _, err := readRecord(ctx, tx, userID, projectID); err != nil {
		return "", err
	}
	item, err := findPath(ctx, tx, projectID, value)
	if err != nil {
		return "", err
	}
	if item.kind != "doc" {
		return "", ErrInvalid
	}
	var body string
	err = tx.QueryRowContext(ctx, `SELECT body FROM syntrofic_tex.project_entries WHERE project_id=$1 AND id=$2`, projectID, item.id).Scan(&body)
	return body, err
}

// TextReplacement materializes a live edit in the same transaction as the tree update.
type TextReplacement func(context.Context, *sql.Tx, string, string, string, string, bool) (UploadedDocument, error)

func (s *Service) WriteTextAtPath(ctx context.Context, userID, projectID, value string, create, track bool,
	change func(string) (string, error), replace TextReplacement) error {
	parts, err := relativeTreePath(value)
	if err != nil {
		return err
	}
	unlock := s.lockTree(projectID)
	defer unlock()
	var folders []uploadFolder
	var previous, written entry
	var replacement UploadedDocument
	err = s.modify(ctx, userID, projectID, editorRole, func(tx *sql.Tx) error {
		var err error
		if _, err := tx.ExecContext(ctx, `SELECT set_config('syntrofic_tex.history_origin', '{"kind":"git-bridge"}', true)`); err != nil {
			return err
		}
		if !create {
			previous, err = findPath(ctx, tx, projectID, value)
			if err != nil {
				return err
			}
		} else {
			parent, count, err := preparePathFolders(ctx, tx, projectID, parts[:len(parts)-1], &folders)
			if err != nil {
				return err
			}
			previous, err = lookupUploadChild(ctx, tx, projectID, parent, parts[len(parts)-1])
			if err != nil {
				return err
			}
			if previous.id == "" && count+len(folders) >= maxProjectEntries+1 {
				return ErrLimit
			}
		}
		if previous.id != "" && previous.kind != "doc" {
			return ErrInvalid
		}
		if track && previous.id != "" {
			features, err := accountfeatures.ForProject(ctx, tx, projectID, s.compile.CompileTimeoutSeconds())
			if err != nil {
				return notFound(err)
			}
			if !features.TrackChanges {
				return ErrTrackingDisabled
			}
		}
		var before string
		if previous.id != "" {
			if err := tx.QueryRowContext(ctx, `SELECT body FROM syntrofic_tex.project_entries WHERE project_id=$1 AND id=$2`, projectID, previous.id).Scan(&before); err != nil {
				return err
			}
		}
		after, err := change(before)
		if err != nil {
			return err
		}
		if !utf8.ValidString(after) || strings.IndexByte(after, 0) >= 0 || utf16Length(after) >= maxEditableChars {
			return ErrInvalid
		}
		if previous.id != "" {
			written = previous
			replacement, err = replace(ctx, tx, projectID, previous.id, userID, after, track)
			return err
		}
		written = entry{id: id(), parentID: previous.parentID, kind: "doc", name: previous.name}
		if err := insertEntry(ctx, tx, projectID, written.id, written.parentID, "doc", written.name, after, nil); err != nil {
			return err
		}
		return touchProject(ctx, tx, projectID, userID)
	})
	if err == nil {
		replacement.Source = "git-bridge"
		s.publishUpload(ctx, projectID, userID, folders, previous, written, replacement)
	}
	return err
}

func preparePathFolders(ctx context.Context, tx *sql.Tx, projectID string, parts []string, folders *[]uploadFolder) (string, int, error) {
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM syntrofic_tex.project_entries WHERE project_id=$1`, projectID).Scan(&count); err != nil {
		return "", 0, err
	}
	root, err := folderID(ctx, tx, projectID, "")
	if err != nil {
		return "", 0, err
	}
	parent, created, err := ensureUploadFolders(ctx, tx, projectID, root, parts, count)
	*folders = created
	return parent, count, err
}

func (s *Service) MakeFolderAtPath(ctx context.Context, userID, projectID, value string) error {
	parts, err := relativeTreePath(value)
	if err != nil {
		return err
	}
	unlock := s.lockTree(projectID)
	defer unlock()
	var folders []uploadFolder
	err = s.modify(ctx, userID, projectID, editorRole, func(tx *sql.Tx) error {
		if _, _, err := preparePathFolders(ctx, tx, projectID, parts, &folders); err != nil {
			return err
		}
		if len(folders) == 0 {
			return ErrConflict
		}
		return touchProject(ctx, tx, projectID, userID)
	})
	if err == nil {
		s.publishPathFolders(ctx, projectID, userID, folders)
	}
	return err
}

func (s *Service) MoveEntryAtPath(ctx context.Context, userID, projectID, from, to string) error {
	parts, err := relativeTreePath(to)
	if err != nil {
		return err
	}
	if strings.HasPrefix(to, from+"/") {
		return ErrInvalid
	}
	unlock := s.lockTree(projectID)
	defer unlock()
	var item entry
	var folders []uploadFolder
	var parent string
	name := path.Base(to)
	err = s.modify(ctx, userID, projectID, editorRole, func(tx *sql.Tx) error {
		var err error
		item, err = findPath(ctx, tx, projectID, from)
		if err != nil {
			return err
		}
		parent, _, err = preparePathFolders(ctx, tx, projectID, parts[:len(parts)-1], &folders)
		if err != nil {
			return err
		}
		if parent == item.parentID && name == item.name {
			return ErrConflict
		}
		_, err = tx.ExecContext(ctx, `UPDATE syntrofic_tex.project_entries SET parent_id=$3,name=$4 WHERE project_id=$1 AND id=$2`, projectID, item.id, parent, name)
		if err != nil {
			return constraintError(err)
		}
		return touchProject(ctx, tx, projectID, userID)
	})
	if err == nil {
		s.publishPathFolders(ctx, projectID, userID, folders)
		if parent != item.parentID {
			s.publishTree(ctx, projectID, "reciveEntityMove", item.id, parent)
		}
		if name != item.name {
			s.publishTree(ctx, projectID, "reciveEntityRename", item.id, name)
		}
	}
	return err
}

func (s *Service) DeleteEntryAtPath(ctx context.Context, userID, projectID, value string) error {
	unlock := s.lockTree(projectID)
	defer unlock()
	var item entry
	err := s.modify(ctx, userID, projectID, editorRole, func(tx *sql.Tx) error {
		var err error
		item, err = findPath(ctx, tx, projectID, value)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_entries WHERE project_id=$1 AND id=$2`, projectID, item.id); err != nil {
			return err
		}
		return touchProject(ctx, tx, projectID, userID)
	})
	if err == nil {
		s.publishTree(ctx, projectID, "removeEntity", item.id, "git-bridge")
	}
	return err
}

func (s *Service) publishPathFolders(ctx context.Context, projectID, userID string, folders []uploadFolder) {
	for _, folder := range folders {
		s.publishTree(ctx, projectID, "reciveNewFolder", folder.parent, folder.folder, userID)
	}
}
