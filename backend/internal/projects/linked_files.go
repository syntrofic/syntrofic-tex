package projects

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path"
	"strings"
	"time"
	"unicode/utf8"
)

var (
	ErrUnlinkedFile      = errors.New("not a linked file")
	ErrReferenceImporter = errors.New("you are not the user who originally imported this file")
)

// LinkedReference is the source metadata exposed by the original file tree.
// Account credentials are stored separately and never travel with the project.
type LinkedReference struct {
	Provider   string    `json:"provider"`
	GroupID    string    `json:"group_id,omitempty"`
	Format     string    `json:"format,omitempty"`
	ImporterID string    `json:"importer_id"`
	ImportedAt time.Time `json:"importedAt"`
}

func (s *Service) CheckLinkedFileAccess(ctx context.Context, userID, projectID string) error {
	return s.checkUploadAccess(ctx, userID, projectID)
}

func (s *Service) LinkedReference(ctx context.Context, userID, projectID, fileID string) (LinkedReference, error) {
	if err := s.CheckLinkedFileAccess(ctx, userID, projectID); err != nil {
		return LinkedReference{}, err
	}
	ref, err := readLinkedReference(ctx, s.db, projectID, fileID)
	if err != nil {
		return LinkedReference{}, err
	}
	if ref.linked.ImporterID != userID {
		return LinkedReference{}, ErrReferenceImporter
	}
	return *ref.linked, nil
}

func readLinkedReference(ctx context.Context, query interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, projectID, fileID string) (entry, error) {
	if !objectID.MatchString(fileID) {
		return entry{}, ErrNotFound
	}
	var linked []byte
	ref := entry{id: fileID, kind: "file"}
	err := query.QueryRowContext(ctx, `
		SELECT parent_id, name, linked_reference FROM syntrofic_tex.project_entries
		WHERE project_id = $1 AND id = $2 AND kind = 'file'`, projectID, fileID).
		Scan(&ref.parentID, &ref.name, &linked)
	if err != nil {
		return entry{}, notFound(err)
	}
	if len(linked) == 0 {
		return entry{}, ErrUnlinkedFile
	}
	if err := json.Unmarshal(linked, &ref.linked); err != nil {
		return entry{}, err
	}
	return ref, nil
}

// SaveLinkedReference publishes the generated bibliography atomically with
// its source and advances the normal project revision and editor tree.
func (s *Service) SaveLinkedReference(ctx context.Context, userID, projectID, parentID, name, refreshing string, source LinkedReference, contents []byte) (File, error) {
	if len(contents) > maxAttachmentBytes {
		return File{}, ErrUploadTooLarge
	}
	if !utf8.Valid(contents) || (source.Provider != "zotero" && source.Provider != "mendeley") {
		return File{}, ErrInvalid
	}
	if refreshing == "" && (!validUploadName(name) || !strings.EqualFold(path.Ext(name), ".bib")) {
		return File{}, ErrInvalid
	}
	if contents == nil {
		contents = []byte{}
	}
	unlock := s.lockTree(projectID)
	defer unlock()

	var previous entry
	linked := File{ID: id(), Hash: GitBlobHash(contents)}
	err := s.modify(ctx, userID, projectID, editorRole, func(tx *sql.Tx) error {
		if refreshing != "" {
			current, err := readLinkedReference(ctx, tx, projectID, refreshing)
			if err != nil {
				return err
			}
			if current.linked.ImporterID != userID {
				return ErrReferenceImporter
			}
			previous, parentID, name = current, current.parentID, current.name
			source = *current.linked
		} else {
			parent, err := folderID(ctx, tx, projectID, parentID)
			if err != nil {
				return err
			}
			parentID = parent
			previous, err = lookupUploadChild(ctx, tx, projectID, parent, name)
			if err != nil {
				return err
			}
			if previous.id != "" {
				return ErrConflict
			}
			var count int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM syntrofic_tex.project_entries
				WHERE project_id = $1`, projectID).Scan(&count); err != nil {
				return err
			}
			if count > maxProjectEntries {
				return ErrLimit
			}
		}
		source.ImporterID, source.ImportedAt = userID, time.Now().UTC()
		encoded, err := json.Marshal(source)
		if err != nil {
			return err
		}
		if previous.id != "" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_entries WHERE project_id=$1 AND id=$2`, projectID, previous.id); err != nil {
				return err
			}
		}
		if _, err := s.insertImportedAttachment(ctx, tx, projectID, linked.ID, parentID, name, "file", "text/plain; charset=utf-8", contents); err != nil {
			return err
		}
		var created time.Time
		err = tx.QueryRowContext(ctx, `UPDATE syntrofic_tex.project_entries SET linked_reference=$3
			WHERE project_id=$1 AND id=$2 RETURNING created_at`, projectID, linked.ID, encoded).Scan(&created)
		if err != nil {
			return err
		}
		linked.Name, linked.Created, linked.LinkedFileData = name, upstreamTimestamp(created), &source
		return touchProject(ctx, tx, projectID, userID)
	})
	if err != nil {
		return File{}, err
	}
	if previous.id != "" {
		s.publishTree(ctx, projectID, "removeEntity", previous.id, "upload")
	}
	s.publishTree(ctx, projectID, "reciveNewFile", parentID, linked, "upload", source, userID)
	return linked, nil
}

func (s *Service) ReindexLinkedReferences(ctx context.Context, projectID, clientID string) {
	s.publishTree(ctx, projectID, "references:keys:updated", []string{}, true, clientID)
}
