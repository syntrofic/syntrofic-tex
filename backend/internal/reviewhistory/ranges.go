package reviewhistory

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
	"unicode/utf16"

	"github.com/Deln0r/ygo"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/anchors"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/tracked"
)

type Comment struct {
	ID       string
	Author   string
	Created  time.Time
	Resolved bool
	Position int
	Length   int
}

type Ranges struct {
	Since    int64
	Comments []Comment
	Changes  []tracked.Change
}

func (r Ranges) Empty() bool {
	return len(r.Comments) == 0 && len(r.Changes) == 0
}

type anchoredComment struct {
	Comment
	Anchor anchors.Range
}

// Read resolves an immutable range snapshot on the historical text replica.
// The live discussion messages remain in the review service.
func Read(ctx context.Context, tx *sql.Tx, project string, version int64, document string) (map[string]Ranges, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT h.document_id, h.since_version, h.comments, h.changes,
		       (SELECT jsonb_agg(encode(payload, 'base64') ORDER BY ordinal)
		          FROM unnest(d.updates) WITH ORDINALITY AS t(payload, ordinal))
		  FROM syntrofic_tex.history_review_ranges h
		  JOIN syntrofic_tex.history_review_documents d
		    ON (d.project_id, d.document_id, d.document_version) = (h.project_id, h.document_id, h.document_version)
		 WHERE h.project_id = $1 AND h.since_version <= $2 AND (h.until_version IS NULL OR h.until_version > $2)
		   AND ($3 = '' OR h.document_id = $3)`, project, version, document)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string]Ranges{}
	for rows.Next() {
		var id string
		var item Ranges
		var comments, changes, updates []byte
		if err := rows.Scan(&id, &item.Since, &comments, &changes, &updates); err != nil {
			return nil, err
		}
		if err := item.resolve(comments, changes, updates); err != nil {
			return nil, err
		}
		result[id] = item
	}
	return result, rows.Err()
}

func (r *Ranges) resolve(comments, changes, updates []byte) error {
	var anchored []anchoredComment
	var refs []tracked.Ref
	var buffers [][]byte
	if err := json.Unmarshal(comments, &anchored); err != nil {
		return err
	}
	if err := json.Unmarshal(changes, &refs); err != nil {
		return err
	}
	if err := json.Unmarshal(updates, &buffers); err != nil {
		return err
	}
	doc := ygo.NewDoc()
	for _, update := range buffers {
		if err := ygo.ApplyUpdate(doc, update); err != nil {
			return err
		}
	}
	text := ygo.NewText(doc, "latex")
	r.Changes = tracked.Resolve(refs, doc, text)
	for _, a := range anchored {
		position, content, err := a.Anchor.Resolve(doc, text)
		if err == nil && content != "" {
			a.Position, a.Length = position, len(utf16.Encode([]rune(content)))
		}
		r.Comments = append(r.Comments, a.Comment)
	}
	return nil
}

// RecordRevision archives a change to a document's review ranges (such as
// resolving a thread) even when it does not change its compiled text.
func RecordRevision(ctx context.Context, tx *sql.Tx, project, actor string) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE syntrofic_tex.projects SET revision = revision + 1, last_updated = CURRENT_TIMESTAMP,
		       last_updated_by = NULLIF($2, '')
		 WHERE id = $1`, project, actor)
	return err
}
