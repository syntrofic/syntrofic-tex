package projects

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
	"github.com/syntrofic/syntrofic-tex/backend/internal/gitbridge"
)

var gitHash = regexp.MustCompile(`^[0-9a-f]{40}$`)

type GitProjectBackend struct {
	service                 *Service
	replaceDocument         func(context.Context, *sql.Tx, string, string, string, string) (UploadedDocument, error)
	enforceGitBridgeFeature bool
}

func (s *Service) GitProjectBackend(replaceDocument func(context.Context, *sql.Tx, string, string, string, string) (UploadedDocument, error)) *GitProjectBackend {
	return &GitProjectBackend{service: s, replaceDocument: replaceDocument}
}

func (s *Service) GitBridgeBackend(replaceDocument func(context.Context, *sql.Tx, string, string, string, string) (UploadedDocument, error)) *GitProjectBackend {
	return &GitProjectBackend{service: s, replaceDocument: replaceDocument, enforceGitBridgeFeature: true}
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
	if record.legacyMember || (write && !editorRole(record.role)) {
		return gitbridge.Snapshot{}, gitbridge.ErrForbidden
	}
	features, err := accountfeatures.ForProject(ctx, tx, projectID, accountfeatures.DefaultCompileTimeout)
	if err != nil {
		return gitbridge.Snapshot{}, gitProjectError(err)
	}
	if b.enforceGitBridgeFeature && !features.GitBridge {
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
	rootID, children, err := readEntries(ctx, tx, projectID, readEntriesFull)
	if err != nil {
		return gitbridge.Snapshot{}, err
	}
	var historySnapshots []rawHistorySnapshot
	if out.State.Head == "" && out.Revision > 1 {
		historySnapshots, err = readGitHistorySnapshots(ctx, tx, projectID, out.Revision, features.Versioning)
		if err != nil {
			return gitbridge.Snapshot{}, err
		}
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
	if len(historySnapshots) > 0 {
		out.History = make([]gitbridge.HistoryCommit, 0, len(historySnapshots))
		for _, snap := range historySnapshots {
			files := make([]gitbridge.File, 0, len(snap.entries))
			skipped := false
			for _, item := range snap.entries {
				data := []byte(item.body)
				if item.kind == "file" {
					data, err = b.service.ResolveHistoricalAttachment(ctx, item.asset, item.gitHash, item.imageObject, item.content)
					if err != nil {
						skipped = true
						break
					}
				}
				if len(data) > remaining {
					skipped = true
					break
				}
				remaining -= len(data)
				files = append(files, gitbridge.File{Path: item.path, Content: data})
			}
			if skipped {
				break
			}
			out.History = append(out.History, gitbridge.HistoryCommit{
				Revision:    snap.version,
				Label:       snap.label,
				Files:       files,
				Updated:     snap.updated,
				AuthorName:  snap.authorName,
				AuthorEmail: snap.authorEmail,
			})
		}
	}
	return out, nil
}

type rawHistoryEntry struct {
	path        string
	kind        string
	body        string
	asset       string
	gitHash     string
	imageObject string
	content     []byte
}

type rawHistorySnapshot struct {
	version     int64
	label       string
	updated     time.Time
	authorName  string
	authorEmail string
	entries     []rawHistoryEntry
}

func readGitHistorySnapshots(ctx context.Context, tx *sql.Tx, projectID string, beforeRevision int64, fullVersioning bool) ([]rawHistorySnapshot, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT ON (l.version)
		       l.version, l.comment, r.changed_at,
		       coalesce(u.first_name, ''), coalesce(u.last_name, ''), coalesce(u.email, '')
		  FROM syntrofic_tex.history_labels l
		  JOIN syntrofic_tex.history_revisions r ON (r.project_id, r.version) = (l.project_id, l.version)
		  LEFT JOIN syntrofic_tex.users u ON u.id = l.user_id
		 WHERE l.project_id = $1 AND l.version > 0 AND l.version < $2
		   AND ($3::boolean OR r.changed_at >= CURRENT_TIMESTAMP - interval '24 hours')
		 ORDER BY l.version ASC, l.created_at ASC, l.id ASC
		 LIMIT 50`, projectID, beforeRevision, fullVersioning)
	if err != nil {
		return nil, err
	}
	var snaps []rawHistorySnapshot
	for rows.Next() {
		var snap rawHistorySnapshot
		var first, last string
		if err := rows.Scan(&snap.version, &snap.label, &snap.updated, &first, &last, &snap.authorEmail); err != nil {
			_ = rows.Close()
			return nil, err
		}
		snap.authorName = strings.TrimSpace(first + " " + last)
		snaps = append(snaps, snap)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	for i := range snaps {
		entryRows, err := tx.QueryContext(ctx, `
			WITH RECURSIVE active AS (
			    SELECT entry_id, parent_id, kind, name, body, asset, git_hash, image_object_id, content
			      FROM syntrofic_tex.history_entries
			     WHERE project_id = $1 AND since_version <= $2 AND (until_version IS NULL OR until_version > $2)
			), tree AS (
			    SELECT active.*, ''::text AS pathname FROM active WHERE parent_id IS NULL
			    UNION ALL
			    SELECT child.*, CASE WHEN tree.pathname = '' THEN child.name ELSE tree.pathname || '/' || child.name END
			      FROM tree JOIN active child ON child.parent_id = tree.entry_id
			)
			SELECT pathname, kind, coalesce(body, ''), coalesce(asset, ''), coalesce(git_hash, ''),
			       coalesce(image_object_id, ''), CASE WHEN kind = 'file' THEN content ELSE NULL END
			  FROM tree
			 WHERE kind IN ('doc', 'file') AND pathname <> ''
			 ORDER BY pathname`, projectID, snaps[i].version)
		if err != nil {
			return nil, err
		}
		for entryRows.Next() {
			var item rawHistoryEntry
			if err := entryRows.Scan(&item.path, &item.kind, &item.body, &item.asset, &item.gitHash, &item.imageObject, &item.content); err != nil {
				_ = entryRows.Close()
				return nil, err
			}
			snaps[i].entries = append(snaps[i].entries, item)
		}
		if err := entryRows.Err(); err != nil {
			_ = entryRows.Close()
			return nil, err
		}
		_ = entryRows.Close()
	}
	return snaps, nil
}

func isLegacyMemberTx(ctx context.Context, tx *sql.Tx, projectID, userID string) (bool, error) {
	var legacy bool
	err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM syntrofic_tex.project_legacy_members
			 WHERE project_id = $1 AND user_id = $2
		)`, projectID, userID).Scan(&legacy)
	return legacy, err
}

func (b *GitProjectBackend) RecordHead(ctx context.Context, projectID, userID string, expected, next gitbridge.State) error {
	expected.Branch, next.Branch = gitBranch(expected.Branch), gitBranch(next.Branch)
	if !validGitHead(next.Head) || next.Revision <= 0 || next.Branch != expected.Branch {
		return gitbridge.ErrInvalid
	}
	err := b.service.modify(ctx, userID, projectID, func(string) bool { return true }, func(tx *sql.Tx) error {
		if legacy, err := isLegacyMemberTx(ctx, tx, projectID, userID); err != nil {
			return err
		} else if legacy {
			return ErrForbidden
		}
		if b.enforceGitBridgeFeature {
			features, err := accountfeatures.ForProject(ctx, tx, projectID, accountfeatures.DefaultCompileTimeout)
			if err != nil {
				return err
			}
			if !features.GitBridge {
				return ErrForbidden
			}
		}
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
