package legacyimport

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/Deln0r/ygo"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/anchors"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/textops"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/tracked"
	"go.mongodb.org/mongo-driver/v2/bson"
)

type documentRanges struct {
	Comments []sourceRange `bson:"comments"`
	Changes  []sourceRange `bson:"changes"`
}
type sourceRange struct {
	ID string `bson:"id"`
	Op struct {
		Insert   *string `bson:"i"`
		Delete   *string `bson:"d"`
		Text     string  `bson:"c"`
		Position int     `bson:"p"`
		Thread   string  `bson:"t"`
		Resolved bool    `bson:"resolved"`
	} `bson:"op"`
	Meta struct {
		User string `bson:"user_id"`
		Date string `bson:"ts"`
	} `bson:"metadata"`
}

func (i *Importer) readDiscussions(ctx context.Context, p *importPlan, project bson.ObjectID) error {
	var err error
	p.Rooms, err = query[room](ctx, i.source, "rooms", bson.M{"project_id": project}, "_id", "thread_id", "resolved")
	if err != nil {
		return err
	}
	roomIDs := make([]bson.ObjectID, 0, len(p.Rooms))
	threadIDs := map[string]bool{}
	for _, room := range p.Rooms {
		roomIDs = append(roomIDs, room.ID)
		thread := sourceKey(room.Thread)
		if threadIDs[thread] {
			return errors.New("duplicate source discussion room")
		}
		threadIDs[thread] = true
		p.author(i.users, sourceID(room.Resolved.User))
	}
	active := map[string]bool{}
	for _, e := range p.Tree {
		if e.Kind != "doc" {
			continue
		}
		if err := validateRanges(e); err != nil {
			return fmt.Errorf("document %s: %w", e.ID, err)
		}
		for _, mark := range e.Ranges.Comments {
			if active[mark.Op.Thread] {
				return fmt.Errorf("thread %s has more than one active source range", mark.Op.Thread)
			}
			active[mark.Op.Thread] = true
		}
	}
	if len(roomIDs) == 0 {
		return nil
	}
	p.Messages, err = query[sourceMessage](ctx, i.source, "messages", bson.M{"room_id": bson.M{"$in": roomIDs}}, "_id", "room_id", "user_id", "content", "timestamp", "edited_at")
	if err != nil {
		return err
	}
	for _, msg := range p.Messages {
		if msg.Content == "" || strings.ContainsRune(msg.Content, 0) || msg.Sent < 0 || (msg.Edited != nil && *msg.Edited < msg.Sent) {
			return fmt.Errorf("invalid source message %s", msg.ID.Hex())
		}
		p.author(i.users, sourceKey(msg.User))
	}
	return nil
}

func validateRanges(e entry) error {
	units := utf16.Encode([]rune(e.Body))
	ids := map[string]bool{}
	for _, change := range e.Ranges.Changes {
		op := change.Op
		if op.Insert == nil && op.Delete == nil || op.Insert != nil && op.Delete != nil {
			return errors.New("invalid source tracked change operation")
		}
		if !spanMatches(units, op.Position, op.Insert) || op.Delete != nil && (*op.Delete == "" || strings.ContainsRune(*op.Delete, 0)) {
			return errors.New("source tracked change does not match document contents")
		}
		if change.ID != "" && (!validID(change.ID) || ids[change.ID]) {
			return errors.New("invalid or duplicate source tracked change ID")
		}
		ids[change.ID] = true
		if _, err := time.Parse(time.RFC3339Nano, change.Meta.Date); err != nil {
			return errors.New("invalid source tracked change time")
		}
	}
	for _, mark := range e.Ranges.Comments {
		if !validID(mark.Op.Thread) || !spanMatches(units, mark.Op.Position, &mark.Op.Text) {
			return errors.New("source comment does not match document contents")
		}
	}
	return nil
}

func spanMatches(units []uint16, start int, value *string) bool {
	if !boundary(units, start) {
		return false
	}
	if value == nil {
		return true
	}
	width := len(utf16.Encode([]rune(*value)))
	return width <= len(units)-start && boundary(units, start+width) && string(utf16.Decode(units[start:start+width])) == *value
}

func boundary(units []uint16, offset int) bool {
	return offset >= 0 && offset <= len(units) && (offset == len(units) || units[offset] < 0xdc00 || units[offset] > 0xdfff)
}

func (w *projectWriter) writeDiscussions(ctx context.Context) error {
	p := w.plan
	rooms := map[string]room{}
	messages := map[bson.ObjectID][]sourceMessage{}
	for _, room := range p.Rooms {
		rooms[sourceKey(room.Thread)] = room
	}
	for _, msg := range p.Messages {
		messages[msg.Room] = append(messages[msg.Room], msg)
	}
	for _, e := range p.Tree {
		if len(e.Ranges.Changes) == 0 && len(e.Ranges.Comments) == 0 {
			continue
		}
		doc, text, err := seedText(e.Body)
		if err != nil {
			return err
		}
		if _, err := w.tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.document_updates (project_id,document_id,payload) VALUES ($1,$2,$3)`, p.ID, e.ID, ygo.EncodeStateAsUpdate(doc)); err != nil {
			return err
		}
		changes := p.trackedChanges(e)
		if len(changes) > 0 {
			if _, err := tracked.Save(ctx, w.tx, p.ID, e.ID, text, changes); err != nil {
				return err
			}
		}
		for _, mark := range e.Ranges.Comments {
			thread := mark.Op.Thread
			r := rooms[thread]
			if err := w.writeThread(ctx, e.ID, thread, text, mark, r, messages[r.ID]); err != nil {
				return err
			}
			delete(rooms, thread)
		}
	}
	for thread, r := range rooms {
		if thread == "" {
			continue
		}
		// Keep surviving conversation text for restore, even if its original
		// document no longer exists in the active project tree.
		_, text, err := seedText("")
		if err != nil {
			return err
		}
		if err := w.writeThread(ctx, stableID(p.ID, thread, "detached"), thread, text, sourceRange{}, r, messages[r.ID]); err != nil {
			return err
		}
	}
	// Upstream timestamps can collide in the same millisecond. The Go chat
	// cursor uses strictly increasing millisecond keys per project.
	global := messages[rooms[""].ID]
	sortMessages(global)
	var previous int64 = -1
	for _, msg := range global {
		sent := max(previous+1, msg.Sent)
		previous = sent
		edited := msg.Edited
		if edited != nil {
			at := max(*edited, sent)
			edited = &at
		}
		if _, err := w.tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_chat_messages(project_id,id,user_id,content,sent_at,edited_at) VALUES ($1,$2,NULLIF($3,''),$4,$5,$6)`, p.ID, msg.ID.Hex(), p.AuthorMapping[sourceKey(msg.User)], msg.Content, sent, edited); err != nil {
			return err
		}
	}
	return nil
}

func sortMessages(msgs []sourceMessage) {
	// Query order is already ascending by ObjectId, which breaks equal-time ties.
	sort.SliceStable(msgs, func(a, b int) bool { return msgs[a].Sent < msgs[b].Sent })
}

func seedText(body string) (*ygo.Doc, *ygo.Text, error) {
	doc := ygo.NewDoc()
	text := ygo.NewText(doc, "latex")
	txn := doc.WriteTxn()
	err := text.Insert(txn, 0, body)
	txn.Commit()
	return doc, text, err
}

func (w *projectWriter) writeThread(ctx context.Context, docID, thread string, text *ygo.Text, mark sourceRange, r room, messages []sourceMessage) error {
	p := w.plan
	start := mark.Op.Position
	width := len(utf16.Encode([]rune(mark.Op.Text)))
	var anchor anchors.Range
	var err error
	if width == 0 {
		anchor, err = anchors.CreatePoint(text, start)
	} else {
		anchor, err = anchors.Create(text, start, start+width)
	}
	if err != nil {
		return err
	}
	creator := p.AuthorMapping[mark.Meta.User]
	created, err := time.Parse(time.RFC3339Nano, mark.Meta.Date)
	if len(messages) > 0 {
		sortMessages(messages)
		if creator == "" {
			creator = p.AuthorMapping[sourceKey(messages[0].User)]
		}
		if err != nil {
			created = time.UnixMilli(messages[0].Sent)
		}
	} else if err != nil {
		created = p.Created
	}
	resolved := r.Resolved.Date
	if resolved.IsZero() && mark.Op.Resolved {
		resolved = p.Updated
	}
	if _, err := w.tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.review_threads(project_id,id,document_id,anchor_start,anchor_end,creator_id,created_at,resolver_id,resolved_at)
	VALUES ($1,$2,$3,$4,$5,NULLIF($6,''),$7,NULLIF($8,''),$9)`, p.ID, thread, docID, anchor.Start, anchor.End, creator, created, p.AuthorMapping[sourceID(r.Resolved.User)], nullableTime(resolved)); err != nil {
		return err
	}
	for _, msg := range messages {
		if len(msg.Content) > 32768 {
			return errors.New("source review message exceeds target size limit")
		}
		var edited any
		if msg.Edited != nil {
			edited = time.UnixMilli(*msg.Edited)
		}
		if _, err := w.tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.review_messages(project_id,thread_id,id,author_id,content,created_at,edited_at)
		VALUES ($1,$2,$3,NULLIF($4,''),$5,$6,$7)`, p.ID, thread, msg.ID.Hex(), p.AuthorMapping[sourceKey(msg.User)], msg.Content, time.UnixMilli(msg.Sent), edited); err != nil {
			return err
		}
	}
	return nil
}

func nullableTime(t time.Time) sql.NullTime { return sql.NullTime{Time: t, Valid: !t.IsZero()} }

func (p *importPlan) trackedChanges(e entry) []tracked.Change {
	changes := make([]tracked.Change, 0, len(e.Ranges.Changes))
	for idx, change := range e.Ranges.Changes {
		id := change.ID
		if id == "" {
			id = stableID(p.ID, e.ID, "tracked", fmt.Sprint(idx))
		}
		at, _ := time.Parse(time.RFC3339Nano, change.Meta.Date)
		changes = append(changes, tracked.Change{ID: id,
			Op:       textops.Operation{Position: change.Op.Position, Insert: change.Op.Insert, Delete: change.Op.Delete},
			Metadata: tracked.Metadata{Author: p.AuthorMapping[change.Meta.User], At: at}})
	}
	return changes
}
