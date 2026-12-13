package history

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type attachmentResolver interface {
	ResolveHistoricalAttachment(context.Context, string, string, string, []byte) ([]byte, error)
}

// Publish sends a committed project tree change to its connected editors.
type Publish func(ctx context.Context, projectID, event string, args ...any)

type Service struct {
	db          *sql.DB
	attachments attachmentResolver
	publish     Publish
}

func New(db *sql.DB, attachments attachmentResolver, publish Publish) *Service {
	return &Service{db: db, attachments: attachments, publish: publish}
}

type user struct {
	ID        string `json:"id"`
	Email     string `json:"email"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
}

type revision struct {
	version                          int64
	name, rootDocument, bibliography string
	changed                          time.Time
	authors                          []*user
	origin                           json.RawMessage
}

type entry struct {
	id, parent, kind, name, pathname string
	body, asset, hash, contentType   string
	imageObject                      string
	contentSHA256                    string
	data                             []byte
	since, version                   int64
	byteLength                       sql.NullInt64
	created                          time.Time
	linked                           *projects.LinkedReference
}

type snapshot struct {
	revision
	byPath map[string]entry
	byID   map[string]entry
}

type label struct {
	ID        string `json:"id"`
	Version   int64  `json:"version"`
	UserID    string `json:"user_id"`
	UserName  string `json:"user_display_name"`
	Comment   string `json:"comment"`
	Created   string `json:"created_at"`
	ChangedAt int64  `json:"lastUpdatedTimestamp"`
	savedBy   *string
}

type projectAccess struct {
	id, userID, role, name string
	version                int64
}

func projectTransaction(ctx context.Context, db *sql.DB, project, userID string, write bool) (*sql.Tx, projectAccess, error) {
	var access projectAccess
	options := &sql.TxOptions{ReadOnly: !write}
	if !write {
		options.Isolation = sql.LevelRepeatableRead
	}
	tx, err := db.BeginTx(ctx, options)
	if err != nil {
		return nil, access, err
	}

	query := `SELECT revision, name FROM syntrofic_tex.projects WHERE id = $1 AND deleted_at IS NULL`
	if write {
		query += ` FOR UPDATE`
	}
	if err := tx.QueryRowContext(ctx, query, project).Scan(&access.version, &access.name); err != nil {
		tx.Rollback()
		return nil, access, normalizeMissing(err)
	}
	query = `SELECT m.role FROM syntrofic_tex.project_members m WHERE m.project_id = $1 AND m.user_id = $2
		AND syntrofic_tex.project_membership_active(m.project_id,m.user_id)
		AND NOT EXISTS (
		    SELECT 1 FROM syntrofic_tex.project_legacy_members l
		     WHERE (l.project_id, l.user_id) = (m.project_id, m.user_id)
		)`
	if write {
		query += ` FOR SHARE`
	}
	if err := tx.QueryRowContext(ctx, query, project, userID).Scan(&access.role); err != nil {
		tx.Rollback()
		return nil, access, normalizeMissing(err)
	}
	access.id = project
	access.userID = userID
	return tx, access, nil
}

func normalizeMissing(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return projects.ErrNotFound
	}
	return err
}

func readRevision(ctx context.Context, tx *sql.Tx, project string, version int64) (revision, error) {
	var item revision
	var origin, authors []byte
	item.version = version
	err := tx.QueryRowContext(ctx, `
		SELECT r.name, coalesce(r.root_doc_id, ''), coalesce(r.main_bibliography_doc_id, ''),
		       r.changed_at, r.origin, syntrofic_tex.history_revision_authors(r.project_id, r.version, r.author_id)
		  FROM syntrofic_tex.history_revisions r
		 WHERE (r.project_id, r.version) = ($1, $2)`, project, version).
		Scan(&item.name, &item.rootDocument, &item.bibliography, &item.changed, &origin, &authors)
	item.origin = origin
	if err == nil {
		err = json.Unmarshal(authors, &item.authors)
	}
	return item, normalizeMissing(err)
}

func readSnapshot(ctx context.Context, tx *sql.Tx, project string, version int64) (snapshot, error) {
	result := snapshot{byPath: map[string]entry{}, byID: map[string]entry{}}
	var err error
	result.revision, err = readRevision(ctx, tx, project, version)
	if err != nil {
		return result, err
	}
	rows, err := tx.QueryContext(ctx, `
		WITH RECURSIVE active AS (
		    SELECT entry_id, parent_id, kind, name, body, asset, git_hash, content_type, image_object_id,
		           doc_version, created_at, since_version,
		           coalesce(byte_size, octet_length(content)) AS byte_length,
		           coalesce(content_sha256, '') AS content_sha256, linked_reference
		      FROM syntrofic_tex.history_entries
		     WHERE project_id = $1 AND since_version <= $2 AND (until_version IS NULL OR until_version > $2)
		), tree AS (
		    SELECT active.*, ''::text AS pathname FROM active WHERE parent_id IS NULL
		    UNION ALL
		    SELECT child.*, CASE WHEN tree.pathname = '' THEN child.name ELSE tree.pathname || '/' || child.name END
		      FROM tree JOIN active child ON child.parent_id = tree.entry_id
		)
		SELECT entry_id, coalesce(parent_id, ''), kind, name, pathname, coalesce(body, ''),
		       coalesce(asset, ''), coalesce(git_hash, ''), coalesce(content_type, ''), coalesce(image_object_id, ''),
		       doc_version, created_at, since_version, byte_length, content_sha256, linked_reference
		  FROM tree`, project, version)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var item entry
		var linked []byte
		if err := rows.Scan(&item.id, &item.parent, &item.kind, &item.name, &item.pathname, &item.body,
			&item.asset, &item.hash, &item.contentType, &item.imageObject, &item.version, &item.created,
			&item.since, &item.byteLength, &item.contentSHA256, &linked); err != nil {
			return result, err
		}
		if len(linked) != 0 {
			if err := json.Unmarshal(linked, &item.linked); err != nil {
				return result, err
			}
		}
		result.byPath[item.pathname] = item
		result.byID[item.id] = item
	}
	return result, rows.Err()
}

func (s *Service) fileBytes(ctx context.Context, tx *sql.Tx, project string, item entry) ([]byte, error) {
	if item.kind == "doc" {
		return []byte(item.body), nil
	}
	if item.kind != "file" {
		return nil, projects.ErrNotFound
	}
	if item.hash != "" && item.imageObject == "" && item.data == nil {
		if err := tx.QueryRowContext(ctx, `
			SELECT content FROM syntrofic_tex.history_entries
			 WHERE (project_id, entry_id, since_version) = ($1, $2, $3)`, project, item.id, item.since).Scan(&item.data); err != nil {
			return nil, normalizeMissing(err)
		}
	}
	return s.attachments.ResolveHistoricalAttachment(ctx, item.asset, item.hash, item.imageObject, item.data)
}

func readLabels(ctx context.Context, tx *sql.Tx, project string) ([]label, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT l.id, l.version, coalesce(l.user_id, ''), l.comment, l.created_at, r.changed_at,
		       coalesce(nullif(trim(concat_ws(' ', u.first_name, u.last_name)), ''), nullif(u.email, ''), 'Anonymous'),
		       coalesce(u.email,''),coalesce(u.first_name,''),coalesce(u.last_name,'')
		  FROM syntrofic_tex.history_labels l
		  JOIN syntrofic_tex.history_revisions r ON (r.project_id, r.version) = (l.project_id, l.version)
		  LEFT JOIN syntrofic_tex.users u ON u.id = l.user_id
		 WHERE l.project_id = $1 ORDER BY l.version DESC, l.created_at, l.id`, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]label, 0)
	for rows.Next() {
		var item label
		var created, changed time.Time
		var author user
		if err := rows.Scan(&item.ID, &item.Version, &item.UserID, &item.Comment, &created, &changed, &item.UserName, &author.Email, &author.FirstName, &author.LastName); err != nil {
			return nil, err
		}
		item.Created = timestamp(created)
		item.ChangedAt = changed.UnixMilli()
		item.savedBy = versionAuthor(&author)
		items = append(items, item)
	}
	return items, rows.Err()
}

func timestamp(value time.Time) string {
	return value.UTC().Format(time.RFC3339Nano)
}

func newID() string {
	var value [12]byte
	rand.Read(value[:])
	return hex.EncodeToString(value[:])
}

func validPath(value string) bool {
	return value != "." && !strings.HasPrefix(value, "/") && !strings.HasPrefix(value, "../") &&
		!strings.ContainsAny(value, "\\\x00") && path.Clean(value) == value
}

func canReview(role string) bool {
	return role == "owner" || role == "readAndWrite" || role == "review"
}

func canWrite(role string) bool {
	return role == "owner" || role == "readAndWrite"
}
