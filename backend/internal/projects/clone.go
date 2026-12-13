package projects

import (
	"context"
	"database/sql"
	"errors"
	"github.com/syntrofic/syntrofic-tex/backend/internal/objectid"
	"net/http"
	"time"
)

type cloneProjectRequest struct {
	ProjectName string `json:"projectName"`
	Tags        []struct {
		ID string `json:"id"`
	} `json:"tags"`

	// The original client can send privileged debug options. Ordinary
	// account sessions get the standard copy behavior.
	IsDebugCopy  bool `json:"isDebugCopy"`
	CloneHistory bool `json:"cloneHistory"`
	CloneRanges  bool `json:"cloneRanges"`
}

type clonedProject struct {
	CreatedProject
	Name        string `json:"name"`
	LastUpdated string `json:"lastUpdated"`
}

func (s *Service) cloneProjectHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	var input cloneProjectRequest
	if err := readJSON(w, r, &input); err != nil {
		return err
	}
	tags := make([]string, 0, len(input.Tags))
	for _, tag := range input.Tags {
		if !objectid.Valid(tag.ID) {
			return ErrInvalid
		}
		tags = append(tags, tag.ID)
	}
	copied, err := s.cloneProject(r.Context(), userID, r.PathValue("projectID"), input.ProjectName, tags)
	if err != nil {
		return err
	}
	return writeJSON(w, copied)
}

func (s *Service) cloneProject(ctx context.Context, userID, sourceID, name string, tags []string) (clonedProject, error) {
	name, err := projectName(name)
	if err != nil {
		return clonedProject{}, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return clonedProject{}, err
	}
	defer tx.Rollback()
	source, err := readRecord(ctx, tx, userID, sourceID)
	if err != nil {
		return clonedProject{}, err
	}
	// An in-flight copy may reuse private image objects. Keep the source live
	// until its new references are committed before a deletion can retire them.
	var locked string
	err = tx.QueryRowContext(ctx, `SELECT id FROM syntrofic_tex.projects
		WHERE id=$1 AND syntrofic_tex.project_membership_active(id,$2) FOR SHARE`, sourceID, userID).Scan(&locked)
	if err != nil {
		return clonedProject{}, notFound(err)
	}
	var owner EditorUser
	err = tx.QueryRowContext(ctx, `
		SELECT id, email, first_name, last_name FROM syntrofic_tex.users WHERE id = $1 AND NOT suspended`, userID).
		Scan(&owner.ID, &owner.Email, &owner.FirstName, &owner.LastName)
	if errors.Is(err, sql.ErrNoRows) {
		return clonedProject{}, ErrForbidden
	}
	if err != nil {
		return clonedProject{}, err
	}
	sourceRoot, children, err := readEntries(ctx, tx, source.id, readEntriesMeta)
	if err != nil {
		return clonedProject{}, err
	}
	projectID, rootID := id(), id()
	if err := s.createEmptyTree(ctx, tx, userID, name, projectID, rootID); err != nil {
		return clonedProject{}, err
	}
	mapping := cloneEntries(children, sourceRoot, rootID)
	if err := mapping.insert(ctx, tx, source.id, projectID); err != nil {
		return clonedProject{}, err
	}
	var updated time.Time
	err = tx.QueryRowContext(ctx, `
		UPDATE syntrofic_tex.projects
		   SET compiler = $2, root_doc_id = $3, image_name = $4, spell_check_language = $5,
		       reference_format = $6, png2pdf = $7, main_bibliography_doc_id = $8
		 WHERE id = $1 RETURNING last_updated`,
		projectID, source.compiler, stringPointer(mapping.root(source.rootDocID)),
		stringPointer(source.imageName), source.spellCheckLanguage, source.referenceFormat,
		source.png2pdf, stringPointer(mapping.root(source.mainBibliographyDocID))).Scan(&updated)
	if err != nil {
		return clonedProject{}, err
	}
	if len(tags) != 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO syntrofic_tex.project_tag_members (user_id, tag_id, project_id)
			SELECT user_id, id, $2 FROM syntrofic_tex.project_tags
			WHERE user_id = $1 AND id = ANY($3)`, userID, projectID, tags); err != nil {
			return clonedProject{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return clonedProject{}, err
	}
	return clonedProject{
		CreatedProject: CreatedProject{ID: projectID, OwnerRef: userID, Owner: owner},
		Name:           name, LastUpdated: upstreamTimestamp(updated),
	}, nil
}

type projectCloneEntries struct {
	from, to, parent []string
}

func cloneEntries(children map[string][]entry, sourceRoot, targetRoot string) projectCloneEntries {
	var mapping projectCloneEntries
	var walk func(string, string)
	walk = func(parent, targetParent string) {
		for _, child := range children[parent] {
			target := id()
			if child.kind == "folder" {
				before := len(mapping.from)
				walk(child.id, target)
				// The original copy reconstructs the folders of copied files.
				if len(mapping.from) == before {
					continue
				}
			}
			mapping.from = append(mapping.from, child.id)
			mapping.to = append(mapping.to, target)
			mapping.parent = append(mapping.parent, targetParent)
		}
	}
	walk(sourceRoot, targetRoot)
	return mapping
}

func (m projectCloneEntries) root(source string) string {
	for index, entryID := range m.from {
		if entryID == source {
			return m.to[index]
		}
	}
	return ""
}

func (m projectCloneEntries) insert(ctx context.Context, tx *sql.Tx, source, target string) error {
	if len(m.from) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_entries
		    (project_id, id, parent_id, kind, name, body, asset, created_at, linked_reference)
		SELECT $2, new_id, new_parent, e.kind, e.name, e.body, e.asset,
		       CASE WHEN e.linked_reference IS NULL THEN CURRENT_TIMESTAMP ELSE e.created_at END,
		       e.linked_reference
		  FROM unnest($3::text[], $4::text[], $5::text[]) map(old_id, new_id, new_parent)
		  JOIN syntrofic_tex.project_entries e ON e.project_id = $1 AND e.id = old_id`,
		source, target, m.from, m.to, m.parent)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_attachments
		    (project_id, entry_id, git_hash, content_type, content, image_object_id, byte_size, content_sha256)
		SELECT $2, new_id, a.git_hash, a.content_type, a.content, a.image_object_id, a.byte_size, a.content_sha256
		  FROM unnest($3::text[], $4::text[]) map(old_id, new_id)
		  JOIN syntrofic_tex.project_attachments a ON a.project_id = $1 AND a.entry_id = old_id`,
		source, target, m.from, m.to)
	return err
}
