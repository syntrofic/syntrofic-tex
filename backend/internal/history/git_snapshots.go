package history

import (
	"context"
	"database/sql"
	"strings"

	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func readGitHistorySnapshots(ctx context.Context, tx *sql.Tx, projectID string, beforeRevision int64, fullVersioning bool) ([]projects.GitHistorySnapshot, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT ON (l.version)
		       l.version, l.comment, r.changed_at, coalesce(l.user_id, '')
		  FROM syntrofic_tex.history_labels l
		  JOIN syntrofic_tex.history_revisions r ON (r.project_id, r.version) = (l.project_id, l.version)
		 WHERE l.project_id = $1 AND l.version > 0 AND l.version < $2
		   AND ($3::boolean OR r.changed_at >= CURRENT_TIMESTAMP - interval '24 hours')
		 ORDER BY l.version ASC, l.created_at ASC, l.id ASC
		 LIMIT 50`, projectID, beforeRevision, fullVersioning)
	if err != nil {
		return nil, err
	}
	var snaps []projects.GitHistorySnapshot
	var authorIDs []string
	userSet := map[string]struct{}{}
	for rows.Next() {
		var snap projects.GitHistorySnapshot
		var uid string
		if err := rows.Scan(&snap.Version, &snap.Label, &snap.Updated, &uid); err != nil {
			_ = rows.Close()
			return nil, err
		}
		authorIDs = append(authorIDs, uid)
		if uid != "" {
			userSet[uid] = struct{}{}
		}
		snaps = append(snaps, snap)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	if len(userSet) > 0 {
		ids := make([]string, 0, len(userSet))
		for id := range userSet {
			ids = append(ids, id)
		}
		profiles, err := iam.LookupProfiles(ctx, tx, ids)
		if err != nil {
			return nil, err
		}
		for i, uid := range authorIDs {
			if p, ok := profiles[uid]; ok {
				snaps[i].AuthorName = strings.TrimSpace(p.FirstName + " " + p.LastName)
				snaps[i].AuthorEmail = p.Email
			}
		}
	}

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
			 ORDER BY pathname`, projectID, snaps[i].Version)
		if err != nil {
			return nil, err
		}
		for entryRows.Next() {
			var item projects.GitHistoryEntry
			if err := entryRows.Scan(&item.Path, &item.Kind, &item.Body, &item.Asset, &item.GitHash, &item.ImageObject, &item.Content); err != nil {
				_ = entryRows.Close()
				return nil, err
			}
			snaps[i].Entries = append(snaps[i].Entries, item)
		}
		if err := entryRows.Err(); err != nil {
			_ = entryRows.Close()
			return nil, err
		}
		_ = entryRows.Close()
	}
	return snaps, nil
}
