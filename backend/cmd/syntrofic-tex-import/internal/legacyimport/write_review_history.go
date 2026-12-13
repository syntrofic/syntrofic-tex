package legacyimport

import (
	"context"
	"encoding/json"
	"reflect"
	"time"
	"unicode/utf16"

	"github.com/Deln0r/ygo"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/anchors"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/tracked"
)

type reviewHistoryComment struct {
	ID       string        `json:"id"`
	Author   string        `json:"author"`
	Created  time.Time     `json:"created"`
	Resolved bool          `json:"resolved"`
	Anchor   anchors.Range `json:"anchor"`
}

func (w *projectWriter) writeReviewHistory(ctx context.Context, v version, previous map[string]entry, threads map[string]sourceMessage, current bool) (map[string]entry, error) {
	p := w.plan
	next := make(map[string]entry)
	if !current {
		for _, e := range v.Tree {
			if len(e.Ranges.Changes) > 0 || len(e.Ranges.Comments) > 0 {
				next[e.ID] = e
			}
		}
	}
	for _, id := range sortedKeys(previous) {
		before := previous[id]
		after, exists := next[id]
		if exists && sameSpans(before, after) {
			continue
		}
		if _, err := w.tx.ExecContext(ctx, `UPDATE syntrofic_tex.history_review_ranges SET until_version=$3
		WHERE project_id=$1 AND document_id=$2 AND until_version IS NULL`, p.ID, id, v.Number); err != nil {
			return nil, err
		}
	}
	for _, id := range sortedKeys(next) {
		e := next[id]
		if before, exists := previous[id]; exists && sameSpans(before, e) {
			continue
		}
		if err := w.writeReviewSnapshot(ctx, v, e, threads); err != nil {
			return nil, err
		}
	}
	return next, nil
}

func sameSpans(a, b entry) bool {
	return a.Body == b.Body && reflect.DeepEqual(a.Ranges, b.Ranges)
}

func (w *projectWriter) writeReviewSnapshot(ctx context.Context, v version, e entry, threads map[string]sourceMessage) error {
	p := w.plan
	doc, text, err := seedText(e.Body)
	if err != nil {
		return err
	}
	comments := make([]reviewHistoryComment, 0, len(e.Ranges.Comments))
	for _, mark := range e.Ranges.Comments {
		start, width := mark.Op.Position, len(utf16.Encode([]rune(mark.Op.Text)))
		var anchor anchors.Range
		if width > 0 {
			anchor, err = anchors.Create(text, start, start+width)
		} else {
			anchor, err = anchors.CreatePoint(text, start)
		}
		if err != nil {
			return err
		}
		at, by := p.Created, ""
		if msg, ok := threads[mark.Op.Thread]; ok {
			at, by = time.UnixMilli(msg.Sent), p.AuthorMapping[sourceKey(msg.User)]
		}
		comments = append(comments, reviewHistoryComment{ID: mark.Op.Thread, Created: at, Author: by, Resolved: mark.Op.Resolved, Anchor: anchor})
	}
	changes, err := tracked.AnchorChanges(text, p.trackedChanges(e))
	if err != nil {
		return err
	}
	rawComments, err := json.Marshal(comments)
	if err != nil {
		return err
	}
	rawChanges, err := json.Marshal(changes)
	if err != nil {
		return err
	}
	// Imported historical replicas only need immutable archive identity.
	// Their negative version cannot collide with live nonnegative doc versions.
	archiveVersion := -1 - v.Number
	if _, err := w.tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.history_review_documents(project_id,document_id,document_version,updates)
	VALUES ($1,$2,$3,ARRAY[$4::bytea])`, p.ID, e.ID, archiveVersion, ygo.EncodeStateAsUpdate(doc)); err != nil {
		return err
	}
	_, err = w.tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.history_review_ranges(project_id,document_id,since_version,document_version,comments,changes)
	VALUES ($1,$2,$3,$4,$5::jsonb,$6::jsonb)`, p.ID, e.ID, v.Number, archiveVersion, rawComments, rawChanges)
	return err
}

func (p *importPlan) firstThreadMessages() map[string]sourceMessage {
	rooms := make(map[string]string, len(p.Rooms))
	for _, r := range p.Rooms {
		if !r.Thread.IsZero() {
			rooms[r.ID.Hex()] = r.Thread.Hex()
		}
	}
	messages := map[string]sourceMessage{}
	for _, msg := range p.Messages {
		if thread := rooms[msg.Room.Hex()]; thread != "" {
			if first, ok := messages[thread]; !ok || msg.Sent < first.Sent {
				messages[thread] = msg
			}
		}
	}
	return messages
}
