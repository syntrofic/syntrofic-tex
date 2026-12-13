package history

import (
	"context"
	"database/sql"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/reviewhistory"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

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
	err = tx.QueryRowContext(ctx, `SELECT revision,name FROM syntrofic_tex.projects
		WHERE id=$1 AND deleted_at IS NULL FOR UPDATE`, projectID).Scan(&access.version, &access.name)
	if err != nil {
		return RestoredDocument{}, normalizeMissing(err)
	}
	var version int64
	err = tx.QueryRowContext(ctx, `
		SELECT r.version
		  FROM syntrofic_tex.history_entries h
		  JOIN syntrofic_tex.history_revisions r ON r.project_id=h.project_id
		   AND r.version>=h.since_version AND r.version<h.until_version
		 WHERE h.project_id=$1 AND h.entry_id=$2 AND h.kind='doc' AND h.until_version IS NOT NULL
		   AND NOT EXISTS (SELECT 1 FROM syntrofic_tex.project_entries live
		                    WHERE live.project_id=h.project_id AND live.id=h.entry_id)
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
	restore.review, err = reviewhistory.Read(ctx, tx, projectID, version, documentID)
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
