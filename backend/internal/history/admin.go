package history

import (
	"context"
	"database/sql"
	"errors"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/collab"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type AdminDeletedDoc struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	DeletedAt time.Time `json:"deletedAt"`
}

// FirstRevisionTime returns the timestamp of the earliest recorded history revision for projectID.
func FirstRevisionTime(ctx context.Context, q postgres.DBTX, projectID string) (*time.Time, error) {
	var changedAt time.Time
	err := q.QueryRowContext(ctx, `
		SELECT changed_at FROM syntrofic_tex.history_revisions
		 WHERE project_id = $1 ORDER BY version LIMIT 1`, projectID).Scan(&changedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &changedAt, nil
}

// ListDeletedDocs returns retained historical documents not present in liveEntryIDs.
func ListDeletedDocs(ctx context.Context, q postgres.DBTX, projectID string, liveEntryIDs map[string]bool) ([]AdminDeletedDoc, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT e.entry_id, e.name, r.changed_at
		  FROM (
		      SELECT DISTINCT ON (h.entry_id) h.entry_id, h.name, h.until_version
		        FROM syntrofic_tex.history_entries h
		       WHERE h.project_id = $1 AND h.kind = 'doc' AND h.until_version IS NOT NULL
		       ORDER BY h.entry_id, h.until_version DESC
		  ) e
		  JOIN syntrofic_tex.history_revisions r ON r.project_id = $1 AND r.version = e.until_version
		 ORDER BY r.changed_at DESC, e.entry_id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []AdminDeletedDoc{}
	for rows.Next() {
		var item AdminDeletedDoc
		if err := rows.Scan(&item.ID, &item.Name, &item.DeletedAt); err != nil {
			return nil, err
		}
		if !liveEntryIDs[item.ID] {
			result = append(result, item)
		}
	}
	return result, rows.Err()
}

type RestoredDocument struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// RestoreDeletedDocument copies a retained document into the root folder for
// a previously authorized administrator. The caller holds the project event
// lock and supplies an audit callback for the transaction.
func (s *Service) RestoreDeletedDocument(ctx context.Context, projectID, documentID, actorID string,
	audit func(*sql.Tx, string, string) error,
) (RestoredDocument, error) {
	if audit == nil {
		return RestoredDocument{}, projects.ErrForbidden
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RestoredDocument{}, err
	}
	defer tx.Rollback()

	access := projectAccess{id: projectID, userID: actorID}
	access.version, access.name, err = projects.LockProjectMetaTx(ctx, tx, projectID)
	if err != nil {
		return RestoredDocument{}, err
	}
	live, err := projects.HasEntry(ctx, tx, projectID, documentID)
	if err != nil {
		return RestoredDocument{}, err
	}
	if live {
		return RestoredDocument{}, projects.ErrNotFound
	}
	var version int64
	err = tx.QueryRowContext(ctx, `
		SELECT r.version
		  FROM syntrofic_tex.history_entries h
		  JOIN syntrofic_tex.history_revisions r ON r.project_id=h.project_id
		   AND r.version>=h.since_version AND r.version<h.until_version
		 WHERE h.project_id=$1 AND h.entry_id=$2 AND h.kind='doc' AND h.until_version IS NOT NULL
		 ORDER BY h.until_version DESC,r.version DESC LIMIT 1`, projectID, documentID).Scan(&version)
	if err != nil {
		return RestoredDocument{}, normalizeMissing(err)
	}
	restore, err := s.beginRestore(ctx, tx, access, version)
	if err != nil {
		return RestoredDocument{}, err
	}
	prior := restore.target.byID[documentID]
	if prior.kind != "doc" {
		return RestoredDocument{}, projects.ErrNotFound
	}
	restore.origin.Kind, restore.origin.Path = "file-restore", prior.pathname
	restore.review, err = collab.ReadHistoryReviewRanges(ctx, tx, projectID, version, documentID)
	if err != nil {
		return RestoredDocument{}, err
	}

	name := restoredDocumentName(restore, prior.name, time.Now())
	root := restore.current.byPath[""]
	created, err := restore.add(ctx, tx, prior, root.id, name)
	if err != nil {
		return RestoredDocument{}, err
	}
	if err := audit(tx, prior.name, created.name); err != nil {
		return RestoredDocument{}, err
	}
	if err := restore.commit(ctx, tx, restore.current.rootDocument, restore.current.bibliography); err != nil {
		return RestoredDocument{}, err
	}
	s.publishRestoration(ctx, restore)
	return RestoredDocument{ID: created.id, Name: created.name}, nil
}

func restoredDocumentName(restore *restoration, filename string, now time.Time) string {
	timestamp := "-" + strings.Replace(now.UTC().Format("20060102-150405.000"), ".", "", 1)
	extension := path.Ext(filename)
	if extension == filename || len(extension) >= 255-len(timestamp) {
		extension = ""
	}
	stem := strings.TrimSuffix(filename, extension)
	for attempt := 1; ; attempt++ {
		suffix := timestamp
		if attempt > 1 {
			suffix += "-" + strconv.Itoa(attempt)
		}
		candidate := shorten(stem, 255-len(suffix)-len(extension)) + suffix + extension
		if restore.result[candidate].id == "" {
			return candidate
		}
	}
}
