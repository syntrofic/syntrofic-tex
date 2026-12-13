package projects

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

func (s *Service) deleteProjectHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	if err := s.deleteProject(r.Context(), userID, r.PathValue("projectID")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Service) deleteProject(ctx context.Context, userID, projectID string) error {
	defer s.lockTree(projectID)()
	err := s.modify(ctx, userID, projectID, func(role string) bool { return role == "owner" },
		func(tx *sql.Tx) error {
			return s.tombstoneProject(ctx, tx, userID, projectID)
		},
	)
	if err == nil {
		s.publishMembership(projectID, MembershipChange{Deleted: true})
	}
	return err
}

func (s *Service) tombstoneProject(ctx context.Context, tx *sql.Tx, actorID, projectID string) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE syntrofic_tex.projects SET deleted_at=CURRENT_TIMESTAMP, deleted_by=$2 WHERE id=$1`,
		projectID, actorID); err != nil {
		return err
	}
	// Personal tags disappear while source and history remain available for recovery.
	_, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_tag_members WHERE project_id=$1`, projectID)
	return err
}

const (
	trashMaintenanceInterval = 15 * time.Minute
	trashMaintenanceBatch    = 100
)

// AdminPurgeProject irreversibly removes an existing tombstone after the
// caller has authorized the site administrator. Its audit shares the transaction.
func (s *Service) AdminPurgeProject(ctx context.Context, projectID string, audit func(*sql.Tx, string) error) error {
	if audit == nil {
		return ErrForbidden
	}
	if !kernel.ValidObjectID(projectID) {
		return ErrNotFound
	}
	return s.purgeProject(ctx, projectID, nil, audit)
}

func (s *Service) purgeProject(ctx context.Context, projectID string, before *time.Time, audit func(*sql.Tx, string) error) error {
	defer s.lockTree(projectID)()
	return postgres.ExecTx(ctx, s.db, func(tx *sql.Tx) error {
		var name string
		err := tx.QueryRowContext(ctx, `SELECT name FROM syntrofic_tex.projects
			WHERE id=$1 AND deleted_at IS NOT NULL AND ($2::timestamptz IS NULL OR deleted_at<$2)
			FOR UPDATE`, projectID, before).Scan(&name)
		if err != nil {
			return notFound(err)
		}
		if audit != nil {
			if err := audit(tx, name); err != nil {
				return err
			}
		}
		// Retirements survive cascades and process restarts. Deduplication lets two
		// purged copies of the same image share a single retirement.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO syntrofic_tex.project_image_retirements(object_id)
			SELECT image_object_id FROM syntrofic_tex.project_attachments WHERE project_id=$1 AND image_object_id IS NOT NULL
			ON CONFLICT DO NOTHING`, projectID); err != nil {
			return err
		}
		s.hooksMu.RLock()
		collectors := slices.Clone(s.purgeImages)
		s.hooksMu.RUnlock()
		for _, collect := range collectors {
			extraIDs, err := collect(ctx, tx, projectID)
			if err != nil {
				return err
			}
			if err := QueueImageRetirementsTx(ctx, tx, extraIDs...); err != nil {
				return err
			}
		}
		if err := postgres.DeleteAuditEntries(ctx, tx, "project", projectID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.projects WHERE id=$1`, projectID)
		return err
	})
}

// ExpireDeletedProjects purges a bounded batch of tombstones older than before.
// A concurrent restore or prior purge removes a project from this batch.
func (s *Service) ExpireDeletedProjects(ctx context.Context, before time.Time) (int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM syntrofic_tex.projects
		WHERE deleted_at<$1 ORDER BY deleted_at,id LIMIT $2`, before, trashMaintenanceBatch)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	var expired int
	var failures error
	for _, id := range ids {
		err := s.purgeProject(ctx, id, &before, nil)
		switch {
		case errors.Is(err, ErrNotFound):
		case err != nil:
			failures = errors.Join(failures, err)
		default:
			expired++
		}
		if ctx.Err() != nil {
			break
		}
	}
	return expired, failures
}

// RunTrashMaintenance expires old tombstones when retention is configured and
// drains private image retirements even when automatic expiration is disabled.
func (s *Service) RunTrashMaintenance(ctx context.Context, retention time.Duration, logger *slog.Logger) {
	if retention <= 0 && s.images == nil {
		return
	}
	ticker := time.NewTicker(trashMaintenanceInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if retention > 0 {
			if _, err := s.ExpireDeletedProjects(ctx, time.Now().Add(-retention)); err != nil && ctx.Err() == nil {
				logger.ErrorContext(ctx, "expire deleted projects", "error", err)
			}
		}
		if err := s.drainRetiredProjectImages(ctx); err != nil && ctx.Err() == nil {
			logger.WarnContext(ctx, "retire purged project images", "error", err)
		}
		if err := s.DrainOrphanBlobs(ctx); err != nil && ctx.Err() == nil {
			logger.WarnContext(ctx, "drain orphan CAS blobs", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) DrainOrphanBlobs(ctx context.Context) error {
	if s.images == nil || s.db == nil {
		return nil
	}
	var failures error
	for range trashMaintenanceBatch {
		processed, err := s.gcOneOrphanBlob(ctx)
		if err != nil {
			failures = errors.Join(failures, err)
		}
		if !processed || ctx.Err() != nil {
			break
		}
	}
	return failures
}

func (s *Service) gcOneOrphanBlob(ctx context.Context) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var digest string
	err = tx.QueryRowContext(ctx, `
		SELECT sha256 FROM syntrofic_tex.blobs
		 WHERE touched_at < CURRENT_TIMESTAMP - interval '15 minutes'
		 ORDER BY touched_at, sha256 LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&digest)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	inUse, err := s.isBlobReferenced(ctx, tx, digest)
	if err != nil {
		return false, err
	}
	if inUse {
		if _, err := tx.ExecContext(ctx, `UPDATE syntrofic_tex.blobs SET touched_at = CURRENT_TIMESTAMP WHERE sha256 = $1`, digest); err != nil {
			return false, err
		}
		return true, tx.Commit()
	}
	if err := s.images.Remove(ctx, digest); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.blobs WHERE sha256 = $1`, digest); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func (s *Service) drainRetiredProjectImages(ctx context.Context) error {
	if s.images == nil {
		return nil
	}
	var failures error
	for range trashMaintenanceBatch {
		retired, err := s.retireProjectImage(ctx)
		if err != nil {
			failures = errors.Join(failures, err)
		}
		if !retired || ctx.Err() != nil {
			break
		}
	}
	return failures
}

func (s *Service) retireProjectImage(ctx context.Context) (bool, error) {
	return s.retireQueuedImage(ctx, "")
}

func (s *Service) retireQueuedImage(ctx context.Context, targetID string) (bool, error) {
	if s.images == nil {
		return false, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var id string
	if targetID != "" {
		err = tx.QueryRowContext(ctx, `
			SELECT object_id FROM syntrofic_tex.project_image_retirements
			 WHERE object_id = $1 FOR UPDATE SKIP LOCKED`, targetID).Scan(&id)
	} else {
		err = tx.QueryRowContext(ctx, `
			SELECT object_id FROM syntrofic_tex.project_image_retirements
			 WHERE next_attempt_at <= CURRENT_TIMESTAMP
			 ORDER BY next_attempt_at,object_id LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&id)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	inUse, err := s.isBlobReferenced(ctx, tx, id)
	if err != nil {
		return false, err
	}
	if !inUse {
		if err := s.images.Remove(ctx, id); err != nil {
			_, retryErr := tx.ExecContext(ctx, `UPDATE syntrofic_tex.project_image_retirements
				SET next_attempt_at=CURRENT_TIMESTAMP+interval '15 minutes' WHERE object_id=$1`, id)
			if retryErr == nil {
				retryErr = tx.Commit()
			}
			return retryErr == nil, errors.Join(err, retryErr)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.blobs WHERE sha256 = $1`, id); err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_image_retirements WHERE object_id=$1`, id); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// AdminProjectIDFromLink resolves the original public link formats for an already
// authorized administrator. It can find retained tombstones without granting access.
func (s *Service) AdminProjectIDFromLink(ctx context.Context, search string) (string, error) {
	if !s.SharesEnabled() || search == "" {
		return "", nil
	}
	token := search
	if address, err := url.Parse(search); err == nil && strings.HasPrefix(address.Path, "/") {
		token = strings.TrimPrefix(address.Path, "/")
		token = strings.TrimPrefix(token, "read/")
	}
	var projectID string
	var err error
	switch {
	case ValidLegacyShareToken(token, true):
		err = s.db.QueryRowContext(ctx, `
			SELECT l.project_id FROM syntrofic_tex.project_legacy_links l
			JOIN syntrofic_tex.projects p ON p.id=l.project_id
			WHERE l.read_digest=$1 AND (l.enabled OR p.deleted_at IS NOT NULL)`, s.legacyDigest("read", token)).Scan(&projectID)
	case ValidLegacyShareToken(token, false):
		err = s.db.QueryRowContext(ctx, `
			SELECT l.project_id FROM syntrofic_tex.project_legacy_links l
			JOIN syntrofic_tex.projects p ON p.id=l.project_id
			WHERE l.edit_digest=$1 AND (l.enabled OR p.deleted_at IS NOT NULL)`, s.legacyDigest("edit", token)).Scan(&projectID)
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return projectID, err
}

// AdminSetProjectDeleted changes the state of a project after the caller has
// verified its administrator. Its audit callback shares the project transaction.
func (s *Service) AdminSetProjectDeleted(ctx context.Context, actorID, projectID string, deleted bool, audit func(*sql.Tx) error) (string, error) {
	if !kernel.ValidObjectID(projectID) || !kernel.ValidObjectID(actorID) || audit == nil {
		return "", ErrInvalid
	}
	defer s.lockTree(projectID)()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var name, owner string
	err = tx.QueryRowContext(ctx, `SELECT name,owner_id FROM syntrofic_tex.projects
		WHERE id=$1 AND (deleted_at IS NULL)=$2 FOR UPDATE`, projectID, deleted).Scan(&name, &owner)
	if err != nil {
		return "", notFound(err)
	}
	if deleted {
		err = s.tombstoneProject(ctx, tx, actorID, projectID)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE syntrofic_tex.projects SET deleted_at=NULL,deleted_by=NULL WHERE id=$1`, projectID)
		if err == nil {
			_, err = tx.ExecContext(ctx, `UPDATE syntrofic_tex.project_members SET trashed=false WHERE project_id=$1 AND user_id=$2`, projectID, owner)
		}
	}
	if err != nil {
		return "", err
	}
	if err := audit(tx); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	if deleted {
		s.publishMembership(projectID, MembershipChange{Deleted: true})
	}
	return name, nil
}

// AdminTransferAllProjects transfers every non-deleted project owned by fromUserID
// to an active (non-suspended) user toUserID, adding a "transferred-from-<email>"
// tag on each transferred project for the recipient.
func (s *Service) AdminTransferAllProjects(
	ctx context.Context,
	fromUserID, toUserID string,
	audit func(*sql.Tx, []string) error,
) (int, error) {
	if !kernel.ValidObjectID(fromUserID) || !kernel.ValidObjectID(toUserID) || fromUserID == toUserID {
		return 0, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	accounts, err := lockTransferAccounts(ctx, tx, fromUserID, toUserID)
	if err != nil {
		return 0, err
	}
	if accounts[toUserID].suspended {
		return 0, ErrForbidden
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT id FROM syntrofic_tex.projects
		 WHERE owner_id = $1 AND deleted_at IS NULL
		 ORDER BY id FOR UPDATE`, fromUserID)
	if err != nil {
		return 0, err
	}
	var projectIDs []string
	for rows.Next() {
		var projectID string
		if err := rows.Scan(&projectID); err != nil {
			_ = rows.Close()
			return 0, err
		}
		projectIDs = append(projectIDs, projectID)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()

	if len(projectIDs) > 0 {
		tagName := "transferred-from-" + accounts[fromUserID].email
		if strings.TrimSpace(accounts[fromUserID].email) == "" {
			tagName = "transferred-from-" + fromUserID
		}
		tagName = truncateUTF16(tagName, 50)
		var tagID string
		err := tx.QueryRowContext(ctx, `
			INSERT INTO syntrofic_tex.project_tags (id, user_id, name)
			VALUES ($1, $2, $3)
			ON CONFLICT (user_id, name) DO UPDATE SET name = EXCLUDED.name
			RETURNING id`, id(), toUserID, tagName).Scan(&tagID)
		if err != nil {
			return 0, err
		}
		for _, projectID := range projectIDs {
			if err := reassignProjectOwner(ctx, tx, projectID, fromUserID, toUserID); err != nil {
				return 0, err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO syntrofic_tex.project_tag_members (user_id, tag_id, project_id)
				VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, toUserID, tagID, projectID); err != nil {
				return 0, err
			}
		}
	}

	if audit != nil {
		if err := audit(tx, projectIDs); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	for _, projectID := range projectIDs {
		s.publishMembership(projectID, MembershipChange{
			Members: true, Invites: true, AccessRequests: true,
			ReconnectUsers: []string{fromUserID, toUserID},
		})
	}
	return len(projectIDs), nil
}

// AdminTransferProject transfers a single non-deleted project to an active user.
func (s *Service) AdminTransferProject(
	ctx context.Context,
	projectID, toUserID string,
	audit func(*sql.Tx, string) error,
) error {
	if !kernel.ValidObjectID(projectID) || !kernel.ValidObjectID(toUserID) {
		return ErrInvalid
	}
	defer s.lockTree(projectID)()

	var previousOwner string
	if err := s.db.QueryRowContext(ctx, `
		SELECT owner_id FROM syntrofic_tex.projects
		 WHERE id = $1 AND deleted_at IS NULL`, projectID).Scan(&previousOwner); err != nil {
		return notFound(err)
	}
	if previousOwner == toUserID {
		return ErrInvalid
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Lock users before projects to match AdminTransferAllProjects and prevent AB-BA deadlocks.
	accounts, err := lockTransferAccounts(ctx, tx, previousOwner, toUserID)
	if err != nil {
		return err
	}
	if accounts[toUserID].suspended {
		return ErrForbidden
	}
	var currentOwner string
	err = tx.QueryRowContext(ctx, `
		SELECT owner_id FROM syntrofic_tex.projects
		 WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`, projectID).Scan(&currentOwner)
	if err != nil {
		return notFound(err)
	}
	if currentOwner != previousOwner {
		return ErrConflict
	}
	if err := reassignProjectOwner(ctx, tx, projectID, previousOwner, toUserID); err != nil {
		return err
	}
	if audit != nil {
		if err := audit(tx, previousOwner); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.publishMembership(projectID, MembershipChange{
		Members: true, Invites: true, AccessRequests: true,
		ReconnectUsers: []string{previousOwner, toUserID},
	})
	return nil
}

// AdminDownloadZip exports a non-deleted project archive for site administrators
// when unrestricted project administration is enabled.
func (s *Service) AdminDownloadZip(ctx context.Context, projectID string) (string, []byte, error) {
	if !kernel.ValidObjectID(projectID) {
		return "", nil, ErrNotFound
	}
	var ownerID string
	err := s.db.QueryRowContext(ctx, `
		SELECT owner_id FROM syntrofic_tex.projects
		 WHERE id = $1 AND deleted_at IS NULL`, projectID).Scan(&ownerID)
	if err != nil {
		return "", nil, notFound(err)
	}
	snapshot, err := s.Snapshot(ctx, ownerID, projectID)
	if err != nil {
		return "", nil, err
	}
	var archive bytes.Buffer
	if err := s.writeProjectZIP(ctx, &archive, snapshot); err != nil {
		return "", nil, err
	}
	return strings.TrimSpace(snapshot.Name) + ".zip", archive.Bytes(), nil
}

type transferAccount struct {
	email     string
	suspended bool
}

func lockTransferAccounts(ctx context.Context, tx *sql.Tx, a, b string) (map[string]transferAccount, error) {
	ids := []string{a, b}
	slices.Sort(ids)
	accounts := make(map[string]transferAccount, 2)
	for _, userID := range ids {
		prof, err := iam.LockNonGuestAccountTx(ctx, tx, userID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		accounts[userID] = transferAccount{email: prof.Email, suspended: prof.Suspended}
	}
	return accounts, nil
}

func reassignProjectOwner(ctx context.Context, tx *sql.Tx, projectID, fromUserID, toUserID string) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE syntrofic_tex.project_members SET role = 'readAndWrite'
		 WHERE project_id = $1 AND user_id = $2`, projectID, fromUserID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_members (project_id, user_id, role, archived, trashed)
		VALUES ($1, $2, 'owner', false, false)
		ON CONFLICT (project_id, user_id) DO UPDATE SET role = 'owner', archived = false, trashed = false`,
		projectID, toUserID); err != nil {
		return err
	}
	if _, err := makeLegacyMemberDirect(ctx, tx, projectID, toUserID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM syntrofic_tex.project_guest_grants
		 WHERE project_id = $1 AND user_id = $2`, projectID, toUserID); err != nil {
		return err
	}
	target, ok, err := iam.LookupProfile(ctx, tx, toUserID)
	if err != nil {
		return err
	}
	if ok && target.EmailVerified && target.Email != "" {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM syntrofic_tex.project_invites
			 WHERE project_id = $1 AND email = lower($2)`, projectID, target.Email); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM syntrofic_tex.project_access_requests
		 WHERE project_id = $1 AND user_id = $2`, projectID, toUserID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE syntrofic_tex.projects SET owner_id = $2 WHERE id = $1`, projectID, toUserID)
	return err
}

func truncateUTF16(value string, maxUnits int) string {
	units := 0
	for idx, r := range value {
		width := 1
		if r > 0xffff {
			width = 2
		}
		if units+width > maxUnits {
			return value[:idx]
		}
		units += width
	}
	return value
}
