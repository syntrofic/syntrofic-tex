package annotations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/Deln0r/ygo"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/anchors"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/reviewhistory"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/tracked"
)

// RestoreDocument attaches the historical ranges to a new document in the
// same transaction that restores its source and file tree. Discussion text,
// edits and replies still come from the current surviving conversation.
func RestoreDocument(ctx context.Context, tx *sql.Tx, project, document, actor, content string, ranges reviewhistory.Ranges) (map[string]*thread, error) {
	if ranges.Empty() {
		return nil, nil
	}
	doc := ygo.NewDoc()
	text := ygo.NewText(doc, "latex")
	change := doc.WriteTxn()
	err := text.Insert(change, 0, content)
	change.Commit()
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.document_updates (project_id, document_id, payload)
		VALUES ($1, $2, $3)`, project, document, ygo.EncodeStateAsUpdate(doc)); err != nil {
		return nil, err
	}
	for i := range ranges.Changes {
		ranges.Changes[i].ID = newID()
	}
	if len(ranges.Changes) > 0 {
		if _, err := tracked.Save(ctx, tx, project, document, text, ranges.Changes); err != nil {
			return nil, err
		}
	}
	ids := make([]string, 0, len(ranges.Comments))
	for _, item := range ranges.Comments {
		newThreadID, err := restoreThread(ctx, tx, project, document, actor, text, item)
		if err != nil {
			return nil, err
		}
		if newThreadID != "" {
			ids = append(ids, newThreadID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	return readThreadData(ctx, tx, project, ids)
}

func restoreThread(ctx context.Context, tx *sql.Tx, project, document, actor string, text *ygo.Text, old reviewhistory.Comment) (string, error) {
	var activeElsewhere bool
	err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
		    SELECT 1 FROM syntrofic_tex.project_entries e
		    WHERE (e.project_id, e.id) = (t.project_id, t.document_id) AND e.id <> $3
		)
		  FROM syntrofic_tex.review_threads t WHERE (t.project_id, t.id) = ($1, $2)`, project, old.ID, document).
		Scan(&activeElsewhere)
	if errors.Is(err, sql.ErrNoRows) {
		// A user explicitly deleted this conversation.
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var anchor anchors.Range
	if old.Length == 0 {
		anchor, err = anchors.CreatePoint(text, old.Position)
	} else {
		anchor, err = anchors.Create(text, old.Position, old.Position+old.Length)
	}
	if err != nil {
		return "", fmt.Errorf("restore comment range: %w", err)
	}
	id := old.ID
	if activeElsewhere {
		id = newID()
		_, err = tx.ExecContext(ctx, `
			INSERT INTO syntrofic_tex.review_threads
			    (project_id,id,document_id,anchor_start,anchor_end,created_at,creator_id,resolved_at,resolver_id)
			SELECT project_id,$3,$4,$5,$6,created_at,creator_id,resolved_at,resolver_id
			  FROM syntrofic_tex.review_threads WHERE (project_id,id) = ($1,$2)`,
			project, old.ID, id, document, anchor.Start, anchor.End)
		if err != nil {
			return "", err
		}
		if err := duplicateMessages(ctx, tx, project, old.ID, id); err != nil {
			return "", err
		}
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE syntrofic_tex.review_threads
		   SET document_id = $3, anchor_start = $4, anchor_end = $5,
		       resolved_at = CASE WHEN $6 THEN coalesce(resolved_at, CURRENT_TIMESTAMP) END,
		       resolver_id = CASE WHEN $6 THEN
		           CASE WHEN resolved_at IS NULL THEN NULLIF($7,'') ELSE resolver_id END
		       END
		 WHERE (project_id,id) = ($1,$2)`, project, id, document, anchor.Start, anchor.End, old.Resolved, actor)
	return id, err
}

func duplicateMessages(ctx context.Context, tx *sql.Tx, project, from, to string) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT id FROM syntrofic_tex.review_messages WHERE (project_id,thread_id) = ($1,$2)
		ORDER BY created_at, id`, project, from)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO syntrofic_tex.review_messages (project_id,thread_id,id,author_id,content,created_at,edited_at)
			SELECT project_id,$4,$5,author_id,content,created_at,edited_at FROM syntrofic_tex.review_messages
			 WHERE (project_id,thread_id,id) = ($1,$2,$3)`, project, from, id, to, newID()); err != nil {
			return err
		}
	}
	return nil
}
