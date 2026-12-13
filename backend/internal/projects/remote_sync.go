package projects

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"

	"github.com/syntrofic/syntrofic-tex/backend/internal/gitbridge"
)

// RemoteSyncOwner returns the owner for the same editor access check used by
// the integration panel. The address is only returned to existing editors.
func (b *GitProjectBackend) RemoteSyncOwner(ctx context.Context, projectID, userID string) (owner bool, email string, err error) {
	tx, err := b.service.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return false, "", err
	}
	defer tx.Rollback()
	record, err := readRecord(ctx, tx, userID, projectID)
	if err != nil {
		return false, "", gitProjectError(err)
	}
	if record.legacyMember || !editorRole(record.role) {
		return false, "", gitbridge.ErrForbidden
	}
	if record.role == "owner" {
		return true, "", nil
	}
	err = tx.QueryRowContext(ctx, `SELECT u.email FROM syntrofic_tex.projects p JOIN syntrofic_tex.users u ON u.id=p.owner_id WHERE p.id=$1`, projectID).Scan(&email)
	return false, email, err
}

// SyncTree applies provider changes and calls update in the same transaction.
// A nil file slice performs a sync-state update without changing the tree.
func (b *GitProjectBackend) SyncTree(ctx context.Context, projectID, userID string, expectedRevision int64, files []gitbridge.File, origin string, update func(*sql.Tx, int64) error) error {
	var tree gitTreeMutation
	if files != nil {
		var err error
		tree, err = planGitTree(files)
		if err != nil {
			return err
		}
	}
	s := b.service
	defer s.lockTree(projectID)()
	var stagedImages []string
	var events []gitTreeEvent
	commitStarted := false
	err := s.modify(ctx, userID, projectID, editorRole, func(tx *sql.Tx) error {
		if legacy, err := isLegacyMemberTx(ctx, tx, projectID, userID); err != nil {
			return err
		} else if legacy {
			return ErrForbidden
		}
		var revision int64
		if err := tx.QueryRowContext(ctx, `SELECT revision FROM syntrofic_tex.projects WHERE id=$1`, projectID).Scan(&revision); err != nil {
			return err
		}
		if revision != expectedRevision {
			return gitbridge.ErrConflict
		}
		if files != nil {
			kind, err := json.Marshal(map[string]string{"kind": origin})
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `SELECT set_config('syntrofic_tex.history_origin', $1, true)`, string(kind)); err != nil {
				return err
			}
			if err := b.applyTree(ctx, tx, projectID, userID, tree, &stagedImages, &events); err != nil {
				return err
			}
			if len(events) > 0 {
				if err := touchProject(ctx, tx, projectID, userID); err != nil {
					return err
				}
				revision++
			}
		}
		if err := update(tx, revision); err != nil {
			return err
		}
		commitStarted = true
		return nil
	})
	if err != nil {
		if !commitStarted {
			s.discardStagedImages(stagedImages)
		}
		return gitProjectError(err)
	}
	for _, event := range events {
		s.publishTree(ctx, projectID, event.name, event.args...)
	}
	return nil
}

// ImportRemoteZIP adds the provider link before the new project becomes visible.
func (b *GitProjectBackend) ImportRemoteZIP(ctx context.Context, userID, name string, archive io.ReaderAt, size int64, update func(*sql.Tx, string, int64) error) (string, error) {
	return b.service.importZip(ctx, userID, name+".zip", archive, size, "", update)
}
