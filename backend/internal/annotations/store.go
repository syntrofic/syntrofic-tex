package annotations

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/persist"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/anchors"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/tracked"
	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type Service struct {
	db             *sql.DB
	publish        func(context.Context, string, string, ...any)
	documents      *collaboration.Store
	lockEvents     func(string) func()
	publishChanges func(context.Context, string, string, string, collaboration.CommitResult)
}

func New(db *sql.DB, publish func(context.Context, string, string, ...any)) *Service {
	return &Service{db: db, publish: publish}
}

type collaborator struct {
	ID        string `json:"id,omitempty"`
	Email     string `json:"email,omitempty"`
	FirstName string `json:"first_name,omitempty"`
	LastName  string `json:"last_name,omitempty"`
}

type message struct {
	ID        string       `json:"id"`
	Content   string       `json:"content"`
	Timestamp int64        `json:"timestamp"`
	Edited    *int64       `json:"edited_at,omitempty"`
	UserID    string       `json:"user_id"`
	User      collaborator `json:"user"`
}

type thread struct {
	Messages   []message     `json:"messages"`
	Resolved   bool          `json:"resolved,omitempty"`
	ResolvedAt *time.Time    `json:"resolved_at,omitempty"`
	ResolverID string        `json:"resolved_by_user_id,omitempty"`
	ResolvedBy *collaborator `json:"resolved_by_user,omitempty"`
}

type annotation struct {
	ID       string
	Document string
	Created  time.Time
	UserID   string
	Anchor   anchors.Range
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

type Ranges struct {
	Changes  []tracked.Change `json:"changes"`
	Comments []rangeChange    `json:"comments"`
	Anchors  []AnchorRef      `json:"-"`
	Tracked  []tracked.Ref    `json:"-"`
}

type AnchorRef struct {
	ID     string        `json:"id"`
	Anchor anchors.Range `json:"anchor"`
}

type documentRanges struct {
	ID     string `json:"id"`
	Ranges Ranges `json:"ranges"`
}

func noRanges() Ranges {
	return Ranges{Changes: []tracked.Change{}, Comments: []rangeChange{}}
}

// DocumentRanges provides existing comment highlights when an editor opens
// a document. The caller has checked both document access and restricted-link
// status. The supplied update is the state that will be sent with joinDoc.
func (s *Service) DocumentRanges(ctx context.Context, project, document string, state []byte) (Ranges, error) {
	return postgres.WithReadTx(ctx, s.db, func(tx *sql.Tx) (Ranges, error) {
		return resolveRanges(ctx, tx, project, document, state)
	})
}

func resolveRanges(ctx context.Context, tx *sql.Tx, project, document string, state []byte) (Ranges, error) {
	ranges := noRanges()
	items, err := readAnnotations(ctx, tx, project, document)
	if err != nil {
		return ranges, err
	}
	ranges.Tracked, err = tracked.Load(ctx, tx, project, document)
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
	ranges.Changes = tracked.Resolve(ranges.Tracked, doc, text)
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
	rows, err := tx.QueryContext(ctx, `
		SELECT a.id, a.document_id, a.created_at, coalesce(a.creator_id, ''), a.anchor_start, a.anchor_end,
		       a.resolved_at IS NOT NULL
		  FROM syntrofic_tex.review_threads a
		  JOIN syntrofic_tex.project_entries d ON (d.project_id, d.id) = (a.project_id, a.document_id)
		 WHERE a.project_id = $1 AND (a.document_id = $2 OR $2 = '')
		 ORDER BY a.created_at, a.id`, project, document)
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
		results = append(results, item)
	}
	return results, rows.Err()
}

func readState(ctx context.Context, tx *sql.Tx, project, document string) ([]byte, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT payload FROM syntrofic_tex.document_updates WHERE project_id = $1 AND document_id = $2 ORDER BY sequence`,
		project, document)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var updates [][]byte
	for rows.Next() {
		var update []byte
		if err := rows.Scan(&update); err != nil {
			return nil, err
		}
		updates = append(updates, update)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(updates) == 0 {
		return nil, projects.ErrNotFound
	}
	return persist.MergeUpdates(updates)
}

func loadUser(ctx context.Context, tx *sql.Tx, id string) (collaborator, error) {
	profiles, err := iam.LookupProfiles(ctx, tx, []string{id})
	if err != nil {
		return collaborator{}, err
	}
	profile, ok := profiles[id]
	if !ok {
		return collaborator{}, projects.ErrNotFound
	}
	return collaborator{
		ID:        profile.ID,
		Email:     profile.Email,
		FirstName: profile.FirstName,
		LastName:  profile.LastName,
	}, nil
}

func missing(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return projects.ErrNotFound
	}
	return err
}

func newID() string {
	var value [12]byte
	rand.Read(value[:])
	return hex.EncodeToString(value[:])
}
