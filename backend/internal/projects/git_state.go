package projects

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"

	"github.com/syntrofic/syntrofic-tex/backend/internal/gitbridge"
)

var gitHash = regexp.MustCompile(`^[0-9a-f]{40}$`)

type GitProjectBackend struct {
	service         *Service
	replaceDocument func(context.Context, *sql.Tx, string, string, string, string) (UploadedDocument, error)
}

func (s *Service) GitProjectBackend(replaceDocument func(context.Context, *sql.Tx, string, string, string, string) (UploadedDocument, error)) *GitProjectBackend {
	return &GitProjectBackend{service: s, replaceDocument: replaceDocument}
}

var _ gitbridge.Backend = (*GitProjectBackend)(nil)

func (b *GitProjectBackend) Snapshot(ctx context.Context, projectID, userID string, write bool) (gitbridge.Snapshot, error) {
	tx, err := b.service.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return gitbridge.Snapshot{}, err
	}
	defer tx.Rollback()
	record, err := readRecord(ctx, tx, userID, projectID)
	if err != nil {
		return gitbridge.Snapshot{}, gitProjectError(err)
	}
	if write && !editorRole(record.role) {
		return gitbridge.Snapshot{}, gitbridge.ErrForbidden
	}
	out := gitbridge.Snapshot{Revision: record.revision}
	out.State, err = readGitHead(ctx, tx, projectID)
	if err != nil {
		return gitbridge.Snapshot{}, err
	}
	var first, last string
	if err := tx.QueryRowContext(ctx, `
		SELECT p.last_updated, coalesce(a.first_name, o.first_name), coalesce(a.last_name, o.last_name),
		       coalesce(a.email, o.email)
		  FROM syntrofic_tex.projects p JOIN syntrofic_tex.users o ON o.id = p.owner_id
		  LEFT JOIN syntrofic_tex.users a ON a.id = p.last_updated_by
		 WHERE p.id = $1`, projectID).Scan(&out.Updated, &first, &last, &out.AuthorEmail); err != nil {
		return gitbridge.Snapshot{}, err
	}
	out.AuthorName = strings.TrimSpace(first + " " + last)
	rootID, children, err := readEntries(ctx, tx, projectID, true)
	if err != nil {
		return gitbridge.Snapshot{}, err
	}
	if err := tx.Commit(); err != nil {
		return gitbridge.Snapshot{}, err
	}
	entries := walkEntries(rootID, children)
	out.Files = make([]gitbridge.File, 0, len(entries))
	remaining := maxArchiveUncompressedBytes
	for _, file := range entries {
		content := []byte(file.body)
		if file.kind == "file" {
			content, err = b.service.attachmentBytes(ctx, file.entry)
			if err != nil {
				return gitbridge.Snapshot{}, err
			}
		}
		if len(content) > remaining {
			return gitbridge.Snapshot{}, gitbridge.ErrInvalid
		}
		remaining -= len(content)
		out.Files = append(out.Files, gitbridge.File{Path: file.path, Content: content})
	}
	return out, nil
}

func (b *GitProjectBackend) RecordHead(ctx context.Context, projectID, userID string, expected, next gitbridge.State) error {
	expected.Branch, next.Branch = gitBranch(expected.Branch), gitBranch(next.Branch)
	if !validGitHead(next.Head) || next.Revision <= 0 || next.Branch != expected.Branch {
		return gitbridge.ErrInvalid
	}
	err := b.service.modify(ctx, userID, projectID, func(string) bool { return true }, func(tx *sql.Tx) error {
		current, err := readGitHead(ctx, tx, projectID)
		if err != nil {
			return err
		}
		var revision int64
		if err := tx.QueryRowContext(ctx, `
			SELECT revision FROM syntrofic_tex.projects WHERE id = $1`, projectID).Scan(&revision); err != nil {
			return err
		}
		if current != expected || revision != next.Revision {
			return gitbridge.ErrConflict
		}
		return writeGitHead(ctx, tx, projectID, next)
	})
	return gitProjectError(err)
}

func readGitHead(ctx context.Context, tx *sql.Tx, projectID string) (gitbridge.State, error) {
	var state gitbridge.State
	err := tx.QueryRowContext(ctx, `
		SELECT head, branch, revision FROM syntrofic_tex.git_project_heads WHERE project_id = $1`,
		projectID).Scan(&state.Head, &state.Branch, &state.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return gitbridge.State{Branch: "main"}, nil
	}
	return state, err
}

func writeGitHead(ctx context.Context, tx *sql.Tx, projectID string, head gitbridge.State) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.git_project_heads (project_id, branch, head, revision)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (project_id) DO UPDATE SET branch = excluded.branch, head = excluded.head, revision = excluded.revision`,
		projectID, head.Branch, head.Head, head.Revision)
	return err
}

func gitBranch(name string) string {
	if name == "" {
		return "main"
	}
	return name
}

func validGitHead(head string) bool {
	return gitHash.MatchString(head) && head != strings.Repeat("0", 40)
}

func gitProjectError(err error) error {
	switch {
	case errors.Is(err, ErrNotFound):
		return gitbridge.ErrNotFound
	case errors.Is(err, ErrForbidden):
		return gitbridge.ErrForbidden
	case errors.Is(err, ErrConflict):
		return gitbridge.ErrConflict
	case errors.Is(err, ErrInvalid), errors.Is(err, ErrLimit):
		return gitbridge.ErrInvalid
	default:
		return err
	}
}
