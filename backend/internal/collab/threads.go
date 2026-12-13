package collab

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/persist"
	"github.com/syntrofic/syntrofic-tex/backend/internal/crdt"
	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

// ReviewEvents delivers review comments and tracked change updates to realtime sockets.
type ReviewEvents struct {
	PublishReview  func(ctx context.Context, projectID, event string, args ...any)
	LockProject    func(projectID string) func()
	PublishTracked func(ctx context.Context, projectID, documentID, author string, result CommitResult)
}

type ReviewService struct {
	db        *sql.DB
	documents *Store
	events    ReviewEvents
}

func NewReviewService(db *sql.DB, documents *Store, events ReviewEvents) *ReviewService {
	return &ReviewService{db: db, documents: documents, events: events}
}

func (s *ReviewService) HasTrackedChanges() bool {
	return s != nil && s.documents != nil
}

func (s *ReviewService) TrackSettings(ctx context.Context, project string) (map[string]bool, error) {
	return TrackingSettings(ctx, s.db, project)
}

type collaborator struct {
	ID        string `json:"id,omitempty"`
	Email     string `json:"email,omitempty"`
	FirstName string `json:"first_name,omitempty"`
	LastName  string `json:"last_name,omitempty"`
}

type reviewMessage struct {
	ID        string       `json:"id"`
	Content   string       `json:"content"`
	Timestamp int64        `json:"timestamp"`
	Edited    *int64       `json:"edited_at,omitempty"`
	UserID    string       `json:"user_id"`
	User      collaborator `json:"user"`
}

type reviewThread struct {
	Messages   []reviewMessage `json:"messages"`
	Resolved   bool            `json:"resolved,omitempty"`
	ResolvedAt *time.Time      `json:"resolved_at,omitempty"`
	ResolverID string          `json:"resolved_by_user_id,omitempty"`
	ResolvedBy *collaborator   `json:"resolved_by_user,omitempty"`
}

type annotation struct {
	ID       string
	Document string
	Created  time.Time
	UserID   string
	Anchor   crdt.Range
	Resolved bool
}

type rangeChange struct {
	ID string `json:"id"`
	Op struct {
		Position int    `json:"p"`
		Content  string `json:"c"`
		ThreadID string `json:"t"`
	} `json:"op"`
	Metadata struct {
		UserID    string    `json:"user_id"`
		Timestamp time.Time `json:"ts"`
	} `json:"metadata"`
	Resolved bool `json:"resolved,omitempty"`
}

type ReviewRanges struct {
	Changes  []TrackedChange `json:"changes"`
	Comments []rangeChange   `json:"comments"`
	Anchors  []AnchorRef     `json:"-"`
	Tracked  []TrackedRef    `json:"-"`
}

type AnchorRef struct {
	ID     string     `json:"id"`
	Anchor crdt.Range `json:"anchor"`
}

type documentRanges struct {
	ID     string       `json:"id"`
	Ranges ReviewRanges `json:"ranges"`
}

func noReviewRanges() ReviewRanges {
	return ReviewRanges{Changes: []TrackedChange{}, Comments: []rangeChange{}}
}

// DocumentRanges loads resolved comment anchors and tracked changes for a document join.
func (store *Store) DocumentRanges(ctx context.Context, project, document string, state []byte) (ReviewRanges, error) {
	return postgres.WithReadTx(ctx, store.db, func(tx *sql.Tx) (ReviewRanges, error) {
		return resolveRanges(ctx, tx, project, document, state)
	})
}

// DocumentRanges loads resolved comment anchors and tracked changes via ReviewService.
func (s *ReviewService) DocumentRanges(ctx context.Context, project, document string, state []byte) (ReviewRanges, error) {
	return postgres.WithReadTx(ctx, s.db, func(tx *sql.Tx) (ReviewRanges, error) {
		return resolveRanges(ctx, tx, project, document, state)
	})
}

func resolveRanges(ctx context.Context, tx *sql.Tx, project, document string, state []byte) (ReviewRanges, error) {
	ranges := noReviewRanges()
	items, err := readAnnotations(ctx, tx, project, document)
	if err != nil {
		return ranges, err
	}
	ranges.Tracked, err = LoadTrackedRefs(ctx, tx, project, document)
	if err != nil || (len(items) == 0 && len(ranges.Tracked) == 0) {
		return ranges, err
	}
	if len(state) == 0 {
		state, err = readState(ctx, tx, project, document)
		if err != nil {
			return ranges, err
		}
	}
	doc := ygo.NewDoc()
	if err := ygo.ApplyUpdate(doc, state); err != nil {
		return ranges, err
	}
	text := ygo.NewText(doc, "latex")
	ranges.Changes = ResolveTrackedRefs(ranges.Tracked, doc, text)
	for _, item := range items {
		ranges.Anchors = append(ranges.Anchors, AnchorRef{ID: item.ID, Anchor: item.Anchor})
		position, content, err := item.Anchor.Resolve(doc, text)
		if err != nil {
			continue
		}
		change := rangeChange{ID: item.ID, Resolved: item.Resolved}
		change.Op.Position, change.Op.Content, change.Op.ThreadID = position, content, item.ID
		change.Metadata.UserID, change.Metadata.Timestamp = item.UserID, item.Created
		ranges.Comments = append(ranges.Comments, change)
	}
	return ranges, nil
}

func readAnnotations(ctx context.Context, tx *sql.Tx, project, document string) ([]annotation, error) {
	entryIDs, err := projects.ListEntryIDs(ctx, tx, project)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, document_id, created_at, coalesce(creator_id, ''), anchor_start, anchor_end,
		       resolved_at IS NOT NULL
		  FROM syntrofic_tex.review_threads
		 WHERE project_id = $1 AND (document_id = $2 OR $2 = '')
		 ORDER BY created_at, id`, project, document)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var results []annotation
	for rows.Next() {
		var item annotation
		if err := rows.Scan(&item.ID, &item.Document, &item.Created, &item.UserID, &item.Anchor.Start,
			&item.Anchor.End, &item.Resolved); err != nil {
			return nil, err
		}
		if !entryIDs[item.Document] {
			continue
		}
		results = append(results, item)
	}
	return results, rows.Err()
}

func readState(ctx context.Context, tx *sql.Tx, project, document string) ([]byte, error) {
	updates, err := loadUpdates(ctx, tx, documentKey{project: project, document: document})
	if err != nil {
		return nil, err
	}
	if len(updates) == 0 {
		return nil, projects.ErrNotFound
	}
	return persist.MergeUpdates(updates)
}

func loadCollaborator(ctx context.Context, tx postgres.DBTX, id string) (collaborator, error) {
	profiles, err := iam.LookupProfiles(ctx, tx, []string{id})
	if err != nil {
		return collaborator{}, err
	}
	profile, ok := profiles[id]
	if !ok {
		return collaborator{}, projects.ErrNotFound
	}
	return profileToCollaborator(profile), nil
}

func profileToCollaborator(p iam.UserProfile) collaborator {
	return collaborator{ID: p.ID, Email: p.Email, FirstName: p.FirstName, LastName: p.LastName}
}

func missingErr(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return projects.ErrNotFound
	}
	return err
}

// RestoreDocument re-attaches historical comment anchors and tracked changes to a restored document inside tx.
func RestoreDocument(ctx context.Context, tx *sql.Tx, project, document, actor, content string, ranges HistoryReviewRanges) (map[string]*reviewThread, error) {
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
		ranges.Changes[i].ID = kernel.NewObjectID()
	}
	if len(ranges.Changes) > 0 {
		if _, err := SaveTrackedChanges(ctx, tx, project, document, text, ranges.Changes); err != nil {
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

func restoreThread(ctx context.Context, tx *sql.Tx, project, document, actor string, text *ygo.Text, old HistoryReviewComment) (string, error) {
	var existingDoc string
	err := tx.QueryRowContext(ctx, `
		SELECT document_id FROM syntrofic_tex.review_threads
		 WHERE (project_id, id) = ($1, $2)`, project, old.ID).Scan(&existingDoc)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	hasDoc, err := projects.HasEntry(ctx, tx, project, existingDoc)
	if err != nil {
		return "", err
	}
	activeElsewhere := hasDoc && existingDoc != document

	var anchor crdt.Range
	if old.Length == 0 {
		anchor, err = crdt.CreatePoint(text, old.Position)
	} else {
		anchor, err = crdt.CreateRange(text, old.Position, old.Position+old.Length)
	}
	if err != nil {
		return "", fmt.Errorf("restore comment range: %w", err)
	}
	id := old.ID
	if activeElsewhere {
		id = kernel.NewObjectID()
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
			 WHERE (project_id,thread_id,id) = ($1,$2,$3)`, project, from, id, to, kernel.NewObjectID()); err != nil {
			return err
		}
	}
	return nil
}
