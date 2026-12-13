package projects

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

type treeEntryRow struct {
	id        string
	parentID  string
	kind      string
	name      string
	hasBody   bool
	body      string
	hasAsset  bool
	asset     string
	hasLinked bool
	linked    []byte
}

type treeAttachmentRow struct {
	entryID      string
	gitHash      string
	contentType  string
	hasContent   bool
	content      []byte
	hasObjectID  bool
	objectID     string
	byteSize     int64
	omitByteSize bool
	sha256       string
}

type treeBlobRow struct {
	digest string
	size   int64
}

type treePatch struct {
	deleteIDs   []string
	entries     []treeEntryRow
	attachments []treeAttachmentRow
	blobs       []treeBlobRow
}

// applyTreePatchTx applies deletions, topologically ordered entry inserts, blob
// touches, and attachment metadata in set-based SQL statements. Callers must
// place parent folders before their children inside patch.entries.
func applyTreePatchTx(ctx context.Context, tx *sql.Tx, projectID string, patch treePatch) (map[string]time.Time, error) {
	if len(patch.deleteIDs) > 0 {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM syntrofic_tex.project_entries
			 WHERE project_id = $1 AND id = ANY($2::text[])`,
			projectID, patch.deleteIDs); err != nil {
			return nil, err
		}
	}

	createdAt := make(map[string]time.Time, len(patch.entries))
	if len(patch.entries) > 0 {
		n := len(patch.entries)
		ids := make([]string, n)
		parents := make([]string, n)
		kinds := make([]string, n)
		names := make([]string, n)
		hasBodies := make([]bool, n)
		bodies := make([]string, n)
		hasAssets := make([]bool, n)
		assets := make([]string, n)
		hasLinkeds := make([]bool, n)
		linkeds := make([]string, n)
		for i, row := range patch.entries {
			ids[i] = row.id
			parents[i] = row.parentID
			kinds[i] = row.kind
			names[i] = row.name
			hasBodies[i] = row.hasBody
			bodies[i] = row.body
			hasAssets[i] = row.hasAsset
			assets[i] = row.asset
			if row.hasLinked && len(row.linked) > 0 {
				hasLinkeds[i] = true
				linkeds[i] = string(row.linked)
			}
		}
		rows, err := tx.QueryContext(ctx, `
			INSERT INTO syntrofic_tex.project_entries
			    (project_id, id, parent_id, kind, name, body, asset, linked_reference)
			SELECT $1, t.id, nullif(t.parent_id, ''), t.kind, t.name,
			       CASE WHEN t.has_body THEN t.body ELSE NULL END,
			       CASE WHEN t.has_asset THEN t.asset ELSE NULL END,
			       CASE WHEN t.has_linked THEN t.linked::jsonb ELSE NULL END
			  FROM unnest($2::text[], $3::text[], $4::text[], $5::text[], $6::boolean[], $7::text[], $8::boolean[], $9::text[], $10::boolean[], $11::text[])
			       AS t(id, parent_id, kind, name, has_body, body, has_asset, asset, has_linked, linked)
			RETURNING id, created_at`,
			projectID, ids, parents, kinds, names, hasBodies, bodies, hasAssets, assets, hasLinkeds, linkeds)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var entryID string
			var ts time.Time
			if err := rows.Scan(&entryID, &ts); err != nil {
				return nil, err
			}
			createdAt[entryID] = ts
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	if len(patch.blobs) > 0 {
		digests := make([]string, len(patch.blobs))
		sizes := make([]int64, len(patch.blobs))
		for i, b := range patch.blobs {
			digests[i] = b.digest
			sizes[i] = b.size
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO syntrofic_tex.blobs (sha256, byte_size, touched_at)
			SELECT DISTINCT ON (b.digest) b.digest, b.sz, CURRENT_TIMESTAMP
			  FROM unnest($1::text[], $2::bigint[]) AS b(digest, sz)
			 ORDER BY b.digest
			ON CONFLICT (sha256) DO UPDATE SET touched_at = CURRENT_TIMESTAMP`,
			digests, sizes); err != nil {
			return nil, err
		}
	}

	if len(patch.attachments) > 0 {
		n := len(patch.attachments)
		entryIDs := make([]string, n)
		hashes := make([]string, n)
		contentTypes := make([]string, n)
		hasContents := make([]bool, n)
		contents := make([][]byte, n)
		hasObjectIDs := make([]bool, n)
		objectIDs := make([]string, n)
		hasSizes := make([]bool, n)
		sizes := make([]int64, n)
		digests := make([]string, n)
		for i, a := range patch.attachments {
			entryIDs[i] = a.entryID
			hashes[i] = a.gitHash
			contentTypes[i] = a.contentType
			hasContents[i] = a.hasContent
			if a.content != nil {
				contents[i] = a.content
			} else {
				contents[i] = []byte{}
			}
			hasObjectIDs[i] = a.hasObjectID
			objectIDs[i] = a.objectID
			hasSizes[i] = !a.omitByteSize
			sizes[i] = a.byteSize
			digests[i] = a.sha256
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO syntrofic_tex.project_attachments
			    (project_id, entry_id, git_hash, content_type, content, image_object_id, byte_size, content_sha256)
			SELECT $1, a.entry_id, a.git_hash, a.content_type,
			       CASE WHEN a.has_content THEN a.content ELSE NULL END,
			       CASE WHEN a.has_obj THEN a.object_id ELSE NULL END,
			       CASE WHEN a.has_size THEN a.byte_size ELSE NULL END,
			       nullif(a.content_sha256, '')
			  FROM unnest($2::text[], $3::text[], $4::text[], $5::boolean[], $6::bytea[], $7::boolean[], $8::text[], $9::boolean[], $10::bigint[], $11::text[])
			       AS a(entry_id, git_hash, content_type, has_content, content, has_obj, object_id, has_size, byte_size, content_sha256)`,
			projectID, entryIDs, hashes, contentTypes, hasContents, contents, hasObjectIDs, objectIDs, hasSizes, sizes, digests); err != nil {
			return nil, err
		}
	}

	return createdAt, nil
}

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
		if !kernel.ValidObjectID(tag.ID) {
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
	prof, err := iam.LookupActiveProfile(ctx, tx, userID)
	if errors.Is(err, sql.ErrNoRows) {
		return clonedProject{}, ErrForbidden
	}
	if err != nil {
		return clonedProject{}, err
	}
	owner := EditorUser{ID: prof.ID, Email: prof.Email, FirstName: prof.FirstName, LastName: prof.LastName}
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

// RestoredEntry describes a live project tree row reconstructed during history restoration.
type RestoredEntry struct {
	ID       string
	ParentID string
	Kind     string
	Name     string
	HasBody  bool
	Body     string
	HasAsset bool
	Asset    string
	Linked   []byte
}

// RestoredAttachment describes attachment bytes/object metadata copied from history.
type RestoredAttachment struct {
	EntryID       string
	GitHash       string
	ContentType   string
	Content       []byte
	ImageObjectID string
	ByteSize      sql.NullInt64
	ContentSHA256 string
}

// DeleteEntryTx deletes a single live entry before recreating a restored item.
func DeleteEntryTx(ctx context.Context, tx *sql.Tx, projectID, entryID string) error {
	_, err := tx.ExecContext(ctx, `
		DELETE FROM syntrofic_tex.project_entries WHERE project_id = $1 AND id = $2`,
		projectID, entryID)
	return err
}

// InsertRestoredEntryTx inserts one restored entry (and optional attachment) using
// applyTreePatchTx and returns its database creation timestamp.
func InsertRestoredEntryTx(ctx context.Context, tx *sql.Tx, projectID string, item RestoredEntry, attachment *RestoredAttachment) (time.Time, error) {
	patch := treePatch{
		entries: []treeEntryRow{{
			id:        item.ID,
			parentID:  item.ParentID,
			kind:      item.Kind,
			name:      item.Name,
			hasBody:   item.HasBody,
			body:      item.Body,
			hasAsset:  item.HasAsset,
			asset:     item.Asset,
			hasLinked: len(item.Linked) > 0,
			linked:    item.Linked,
		}},
	}
	if attachment != nil {
		patch.attachments = []treeAttachmentRow{{
			entryID:      attachment.EntryID,
			gitHash:      attachment.GitHash,
			contentType:  attachment.ContentType,
			hasContent:   attachment.Content != nil,
			content:      attachment.Content,
			hasObjectID:  attachment.ImageObjectID != "",
			objectID:     attachment.ImageObjectID,
			byteSize:     attachment.ByteSize.Int64,
			omitByteSize: !attachment.ByteSize.Valid,
			sha256:       attachment.ContentSHA256,
		}}
	}
	createdAt, err := applyTreePatchTx(ctx, tx, projectID, patch)
	if err != nil {
		return time.Time{}, err
	}
	return createdAt[item.ID], nil
}

// LockProjectMetaTx acquires a FOR UPDATE lock on an active project row for admin restore.
func LockProjectMetaTx(ctx context.Context, tx *sql.Tx, projectID string) (revision int64, name string, err error) {
	err = tx.QueryRowContext(ctx, `
		SELECT revision, name FROM syntrofic_tex.projects
		 WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`, projectID).Scan(&revision, &name)
	return revision, name, notFound(err)
}

// CommitTreeRestoreTx records syntrofic_tex.history_origin in tx and bumps project revision/root docs.
// Callers must run any doc/review writes prior to this call because AFTER UPDATE OF revision triggers
// snapshot both project_entries and review tables.
func CommitTreeRestoreTx(ctx context.Context, tx *sql.Tx, projectID, actorID, historyOriginJSON, rootDocID, mainBibDocID string) error {
	if err := postgres.SetLocal(ctx, tx, "syntrofic_tex.history_origin", historyOriginJSON); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
		UPDATE syntrofic_tex.projects
		   SET revision = revision + 1, last_updated = CURRENT_TIMESTAMP, last_updated_by = $2,
		       root_doc_id = NULLIF($3, ''), main_bibliography_doc_id = NULLIF($4, '')
		 WHERE id = $1`, projectID, actorID, rootDocID, mainBibDocID)
	return err
}
