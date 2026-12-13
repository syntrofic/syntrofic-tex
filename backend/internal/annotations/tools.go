package annotations

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/Deln0r/ygo"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/anchors"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/tracked"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type ProjectComment struct {
	ThreadID, File, Text string
	Resolved             bool
	ResolvedBy           *collaborator
	Messages             []message
}

type ProjectChange struct {
	File   string
	Change tracked.Change
	Author collaborator
}

var (
	ErrEmptySelection     = errors.New("selection is absent from the current file; read_file again")
	ErrAmbiguousSelection = errors.New("selection occurs more than once; give unique surrounding context")
	ErrSelectionContext   = errors.New("text must appear exactly once in context")
)

func (s *Service) reviewTransaction(ctx context.Context, user, project string, write bool, perform func(*sql.Tx, access) error) error {
	if !kernel.ValidObjectID(project) || !kernel.ValidObjectID(user) {
		return projects.ErrNotFound
	}
	options := &sql.TxOptions{ReadOnly: !write}
	if !write {
		options.Isolation = sql.LevelRepeatableRead
	}
	tx, err := s.db.BeginTx(ctx, options)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	role, err := authorize(ctx, tx, project, user, write)
	if err != nil {
		return err
	}
	return perform(tx, access{user: user, project: project, role: role})
}

func readReviewPaths(ctx context.Context, tx *sql.Tx, project string) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx, `
		WITH RECURSIVE paths AS (
		    SELECT id,kind,''::text AS pathname FROM syntrofic_tex.project_entries
		    WHERE project_id=$1 AND parent_id IS NULL
		    UNION ALL
		    SELECT e.id,e.kind,concat_ws('/',nullif(p.pathname,''),e.name)
		    FROM syntrofic_tex.project_entries e JOIN paths p ON p.id=e.parent_id
		    WHERE e.project_id=$1
		)
		SELECT id,pathname FROM paths WHERE kind='doc'`, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	paths := map[string]string{}
	for rows.Next() {
		var id, path string
		if err := rows.Scan(&id, &path); err != nil {
			return nil, err
		}
		paths[id] = path
	}
	return paths, rows.Err()
}

func (s *Service) ProjectComments(ctx context.Context, user, project string, includeResolved bool) ([]ProjectComment, error) {
	result := []ProjectComment{}
	err := s.reviewTransaction(ctx, user, project, false, func(tx *sql.Tx, caller access) error {
		paths, err := readReviewPaths(ctx, tx, caller.project)
		if err != nil {
			return err
		}
		threads, err := readThreadData(ctx, tx, caller.project, nil)
		if err != nil {
			return err
		}
		documents, err := readDocumentRanges(ctx, tx, caller.project)
		if err != nil {
			return err
		}
		for _, document := range documents {
			for _, mark := range document.Ranges.Comments {
				thread := threads[mark.ID]
				if thread == nil || thread.Resolved && !includeResolved {
					continue
				}
				result = append(result, ProjectComment{ThreadID: mark.ID, File: paths[document.ID], Text: mark.Op.Content,
					Resolved: thread.Resolved, ResolvedBy: thread.ResolvedBy, Messages: thread.Messages})
			}
		}
		return nil
	})
	return result, err
}

// AddProjectComment selects the current text and records its stable CRDT range
// while holding the same project transaction used by editor changes.
func (s *Service) AddProjectComment(ctx context.Context, user, project, path, selection string, contextText *string, content string) (string, error) {
	if !validMessage(content) || selection == "" || !fs.ValidPath(path) || path == "." || s.documents == nil {
		return "", projects.ErrInvalid
	}
	id := newID()
	err := s.reviewTransaction(ctx, user, project, true, func(tx *sql.Tx, caller access) error {
		paths, err := readReviewPaths(ctx, tx, caller.project)
		if err != nil {
			return err
		}
		for document, name := range paths {
			if name == path {
				return s.commentSelection(ctx, tx, caller, document, id, selection, contextText, content)
			}
		}
		return projects.ErrNotFound
	})
	return id, err
}

func (s *Service) commentSelection(ctx context.Context, tx *sql.Tx, caller access, document, id, selection string, contextText *string, content string) error {
	if err := s.documents.SeedInTx(ctx, tx, collaboration.Name(caller.project, document)); err != nil {
		return err
	}
	state, err := readState(ctx, tx, caller.project, document)
	if err != nil {
		return err
	}
	doc := ygo.NewDoc()
	if err := ygo.ApplyUpdate(doc, state); err != nil {
		return err
	}
	text := ygo.NewText(doc, "latex")
	body := text.String()
	pos, err := findSelection(body, selection, contextText)
	if err != nil {
		return err
	}
	from := len(utf16.Encode([]rune(body[:pos])))
	to := from + len(utf16.Encode([]rune(selection)))
	anchor, err := anchors.Create(text, from, to)
	if err != nil {
		return err
	}
	return s.writeMessage(ctx, tx, caller, id, commentInput{Document: document, Anchor: &anchor, Content: content})
}

func findSelection(body, selection string, contextText *string) (int, error) {
	search := selection
	if contextText != nil {
		search = *contextText
		if strings.Count(search, selection) != 1 {
			return 0, ErrSelectionContext
		}
	}
	switch matches := strings.Count(body, search); {
	case matches == 0:
		return 0, ErrEmptySelection
	case matches > 1:
		return 0, ErrAmbiguousSelection
	}
	return strings.Index(body, search) + strings.Index(search, selection), nil
}

func (s *Service) ReplyProjectComment(ctx context.Context, user, project, thread, content string) error {
	if !kernel.ValidObjectID(thread) || !validMessage(content) {
		return projects.ErrInvalid
	}
	return s.reviewTransaction(ctx, user, project, true, func(tx *sql.Tx, caller access) error {
		return s.writeMessage(ctx, tx, caller, thread, commentInput{Content: content})
	})
}

func (s *Service) UpdateProjectComment(ctx context.Context, user, project, thread, message, content string) error {
	if !kernel.ValidObjectID(thread) || !kernel.ValidObjectID(message) || !validMessage(content) {
		return projects.ErrInvalid
	}
	return s.reviewTransaction(ctx, user, project, true, func(tx *sql.Tx, caller access) error {
		return s.updateMessage(ctx, tx, caller, thread, message, content)
	})
}

func (s *Service) ResolveProjectComment(ctx context.Context, user, project, thread string, resolved bool) error {
	if !kernel.ValidObjectID(thread) {
		return projects.ErrInvalid
	}
	return s.reviewTransaction(ctx, user, project, true, func(tx *sql.Tx, caller access) error {
		document, _, err := findThread(ctx, tx, caller.project, thread)
		if err != nil {
			return err
		}
		return s.resolveThread(ctx, tx, caller, document, thread, resolved)
	})
}

func (s *Service) DeleteProjectComment(ctx context.Context, user, project, thread, message string) (bool, error) {
	if !kernel.ValidObjectID(thread) || !kernel.ValidObjectID(message) {
		return false, projects.ErrInvalid
	}
	first := false
	err := s.reviewTransaction(ctx, user, project, true, func(tx *sql.Tx, caller access) error {
		document, _, err := findThread(ctx, tx, caller.project, thread)
		if err != nil {
			return err
		}
		var initial string
		err = tx.QueryRowContext(ctx, `SELECT id FROM syntrofic_tex.review_messages WHERE project_id=$1 AND thread_id=$2
			ORDER BY created_at,id LIMIT 1`, caller.project, thread).Scan(&initial)
		if err != nil {
			return missing(err)
		}
		first = message == initial
		if first {
			return s.removeThread(ctx, tx, caller, document, thread)
		}
		return s.removeMessage(ctx, tx, caller, thread, message, false)
	})
	return first, err
}

func (s *Service) ProjectTrackedChanges(ctx context.Context, user, project string) ([]ProjectChange, error) {
	result := []ProjectChange{}
	err := s.reviewTransaction(ctx, user, project, false, func(tx *sql.Tx, caller access) error {
		paths, err := readReviewPaths(ctx, tx, caller.project)
		if err != nil {
			return err
		}
		documents, err := readDocumentRanges(ctx, tx, caller.project)
		if err != nil {
			return err
		}
		people := map[string]collaborator{}
		for _, document := range documents {
			for _, item := range document.Ranges.Changes {
				author, ok := people[item.Metadata.Author]
				if !ok && item.Metadata.Author != "" {
					author, err = loadUser(ctx, tx, item.Metadata.Author)
					if err != nil && !errors.Is(err, projects.ErrNotFound) {
						return err
					}
					people[item.Metadata.Author] = author
				}
				result = append(result, ProjectChange{File: paths[document.ID], Change: item, Author: author})
			}
		}
		return nil
	})
	return result, err
}

func (s *Service) ResolveProjectChanges(ctx context.Context, user, project string, selected []string, reject bool) error {
	if len(selected) == 0 || len(selected) > 1000 || s.documents == nil {
		return projects.ErrInvalid
	}
	for _, id := range selected {
		if !kernel.ValidObjectID(id) {
			return projects.ErrInvalid
		}
	}
	if s.lockEvents != nil && kernel.ValidObjectID(project) {
		defer s.lockEvents(project)()
	}
	byDocument := map[string][]string{}
	caller := access{project: project, user: user}
	err := s.reviewTransaction(ctx, user, project, false, func(tx *sql.Tx, current access) error {
		if !canTrackEdit(current.role) {
			return projects.ErrForbidden
		}
		caller = current
		documents, err := readDocumentRanges(ctx, tx, caller.project)
		if err != nil {
			return err
		}
		byID := map[string]string{}
		for _, doc := range documents {
			for _, change := range doc.Ranges.Changes {
				byID[change.ID] = doc.ID
			}
		}
		for _, id := range slices.Compact(slices.Sorted(slices.Values(selected))) {
			document := byID[id]
			if document == "" {
				return projects.ErrNotFound
			}
			byDocument[document] = append(byDocument[document], id)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, document := range slices.Sorted(maps.Keys(byDocument)) {
		if err := s.applyTrackedChanges(ctx, caller, document, byDocument[document], reject); err != nil {
			return err
		}
	}
	return nil
}
