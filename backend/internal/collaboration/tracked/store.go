package tracked

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/Deln0r/ygo"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/anchors"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/textops"
)

const guests = "__guests__"

type Queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type Ref struct {
	ID       string        `json:"id"`
	Anchor   anchors.Range `json:"anchor"`
	Delete   *string       `json:"deleted,omitempty"`
	Metadata Metadata      `json:"metadata"`
}

func Load(ctx context.Context, db Queryer, project, document string) ([]Ref, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id, anchor_start, anchor_end, deleted_text, coalesce(author_id, ''), created_at
		  FROM syntrofic_tex.review_changes
		 WHERE (project_id, document_id) = ($1, $2) ORDER BY ordinal`, project, document)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	changes := []Ref{}
	for rows.Next() {
		var item Ref
		if err := rows.Scan(&item.ID, &item.Anchor.Start, &item.Anchor.End, &item.Delete,
			&item.Metadata.Author, &item.Metadata.At); err != nil {
			return nil, err
		}
		changes = append(changes, item)
	}
	return changes, rows.Err()
}

func Resolve(refs []Ref, doc *ygo.Doc, text *ygo.Text) []Change {
	changes := make([]Change, 0, len(refs))
	for _, ref := range refs {
		position, content, err := ref.Anchor.Resolve(doc, text)
		if err != nil || (ref.Delete == nil && content == "") {
			continue
		}
		operation := textops.Operation{Position: position, Delete: ref.Delete}
		if ref.Delete == nil {
			operation.Insert = &content
		}
		changes = append(changes, Change{ID: ref.ID, Op: operation, Metadata: ref.Metadata})
	}
	return changes
}

type anchoredRecord struct {
	ID      string    `json:"id"`
	Ordinal int       `json:"ordinal"`
	Author  string    `json:"author"`
	At      time.Time `json:"at"`
	Start   string    `json:"start"`
	End     string    `json:"end"`
	Deleted *string   `json:"deleted"`
}

// AnchorChanges represents each tracked operation as a stable position on a
// text replica. Live persistence and offline snapshots use the same anchors.
func AnchorChanges(text *ygo.Text, changes []Change) ([]Ref, error) {
	refs := make([]Ref, 0, len(changes))
	for _, change := range changes {
		var anchor anchors.Range
		var err error
		if change.Op.Insert != nil {
			anchor, err = anchors.Create(text, change.Op.Position, change.Op.Position+units(*change.Op.Insert))
		} else {
			anchor, err = anchors.CreatePoint(text, change.Op.Position)
		}
		if err != nil {
			return nil, err
		}
		refs = append(refs, Ref{ID: change.ID, Anchor: anchor, Delete: change.Op.Delete, Metadata: change.Metadata})
	}
	return refs, nil
}

// Save replaces the document's tracked ranges while holding the same
// transaction and project lock used for its collaboration state.
func Save(ctx context.Context, tx *sql.Tx, project, document string, text *ygo.Text, changes []Change) ([]Ref, error) {
	refs, err := AnchorChanges(text, changes)
	if err != nil {
		return nil, err
	}
	records := make([]anchoredRecord, 0, len(refs))
	for i, ref := range refs {
		records = append(records, anchoredRecord{ID: ref.ID, Ordinal: i, Author: ref.Metadata.Author,
			At: ref.Metadata.At, Start: ref.Anchor.Start, End: ref.Anchor.End, Deleted: ref.Delete})
	}
	payload, err := json.Marshal(records)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM syntrofic_tex.review_changes WHERE (project_id, document_id) = ($1, $2)`, project, document); err != nil {
		return nil, err
	}
	if len(records) != 0 {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO syntrofic_tex.review_changes
			    (project_id, document_id, id, ordinal, author_id, created_at, anchor_start, anchor_end, deleted_text)
			SELECT $1, $2, id, ordinal, NULLIF(author, ''), "at", start, "end", deleted
			  FROM jsonb_to_recordset($3::jsonb) AS item
			      (id text, ordinal integer, author text, "at" timestamptz, start text, "end" text, deleted text)`,
			project, document, payload)
	}
	return refs, err
}

func Configured(ctx context.Context, db Queryer, project string) (map[string]bool, error) {
	values := map[string]bool{}
	var data []byte
	err := db.QueryRowContext(ctx, `
		SELECT enabled FROM syntrofic_tex.review_tracking_settings WHERE project_id = $1`, project).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return values, nil
	}
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(data, &values)
	return values, err
}

func Settings(ctx context.Context, db Queryer, project string) (map[string]bool, error) {
	values, err := Configured(ctx, db, project)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `
		SELECT m.user_id, m.role FROM syntrofic_tex.project_members m
		  JOIN syntrofic_tex.users u ON u.id = m.user_id
		 WHERE m.project_id = $1 AND u.issuer <> 'syntrofic:project-guest' AND NOT EXISTS (
		       SELECT 1 FROM syntrofic_tex.project_legacy_members l WHERE (l.project_id, l.user_id) = (m.project_id, m.user_id)
		 )`, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	current := map[string]bool{}
	if values[guests] {
		current[guests] = true
	}
	for rows.Next() {
		var id, role string
		if err := rows.Scan(&id, &role); err != nil {
			return nil, err
		}
		if role == "review" || values[id] {
			current[id] = true
		}
	}
	return current, rows.Err()
}

// SetSettings parses the upstream project-wide replacement operation. Nil
// preserves the existing per-member choices when only the guest policy changes.
func SetSettings(ctx context.Context, tx *sql.Tx, project string, members map[string]bool, guest *bool) (map[string]bool, error) {
	values, err := Configured(ctx, tx, project)
	if err != nil {
		return nil, err
	}
	guestEnabled := values[guests]
	if members != nil {
		values = map[string]bool{}
		for id, enabled := range members {
			if enabled {
				values[id] = true
			}
		}
	}
	if guest != nil {
		guestEnabled = *guest
	}
	if guestEnabled {
		values[guests] = true
	} else {
		delete(values, guests)
	}
	data, err := json.Marshal(values)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.review_tracking_settings (project_id, enabled) VALUES ($1, $2)
		ON CONFLICT (project_id) DO UPDATE SET enabled = EXCLUDED.enabled`, project, data); err != nil {
		return nil, err
	}
	return Settings(ctx, tx, project)
}

// Mode assigns anonymous edits to the guest policy and keeps their synthetic
// identity out of the review payload given to other project members.
func Mode(ctx context.Context, tx *sql.Tx, project, user, role string) (bool, string, error) {
	var anonymous bool
	if err := tx.QueryRowContext(ctx, `
		SELECT issuer = 'syntrofic:project-guest' FROM syntrofic_tex.users WHERE id = $1`, user).Scan(&anonymous); err != nil {
		return false, "", err
	}
	values, err := Configured(ctx, tx, project)
	if err != nil {
		return false, "", err
	}
	if anonymous {
		return role == "review" || values[guests], "", nil
	}
	return role == "review" || values[user], user, nil
}
