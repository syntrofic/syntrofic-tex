package history

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"slices"

	"github.com/syntrofic/syntrofic-tex/backend/internal/collab"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type updatesResponse struct {
	Updates []update `json:"updates"`
	Next    *int64   `json:"nextBeforeTimestamp,omitempty"`
}

type update struct {
	From       int64              `json:"fromV"`
	To         int64              `json:"toV"`
	Meta       changeMeta         `json:"meta"`
	Labels     []label            `json:"labels"`
	Pathnames  []string           `json:"pathnames"`
	ProjectOps []projectOperation `json:"project_ops"`
}

type operationPath struct {
	Pathname    string `json:"pathname"`
	NewPathname string `json:"newPathname,omitempty"`
}

type projectOperation struct {
	Add    *operationPath `json:"add,omitempty"`
	Remove *operationPath `json:"remove,omitempty"`
	Rename *operationPath `json:"rename,omitempty"`
	At     int64          `json:"atV"`
}

func retainedVersions(ctx context.Context, tx *sql.Tx, project string, from, to int64, limit int, descending bool) ([]int64, error) {
	order := "ASC"
	if descending {
		order = "DESC"
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT version FROM syntrofic_tex.history_revisions
		 WHERE project_id = $1 AND version > $2 AND version <= $3
		 ORDER BY version `+order+` LIMIT $4`, project, from, to, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var versions []int64
	for rows.Next() {
		var version int64
		if err := rows.Scan(&version); err != nil {
			return nil, err
		}
		versions = append(versions, version)
	}
	return versions, rows.Err()
}

func timeline(ctx context.Context, tx *sql.Tx, project string, before int64, count int) (updatesResponse, error) {
	result := updatesResponse{Updates: []update{}}
	allLabels, err := readLabels(ctx, tx, project)
	if err != nil {
		return result, err
	}
	labels := make(map[int64][]label)
	for _, item := range allLabels {
		labels[item.Version] = append(labels[item.Version], item)
	}
	versions, err := retainedVersions(ctx, tx, project, 0, before, count+1, true)
	if err != nil {
		return result, err
	}
	if len(versions) > count {
		result.Next = &versions[count]
		versions = versions[:count]
	}
	var previous snapshot
	for _, version := range versions {
		current := previous
		if current.byID == nil || version != current.version {
			current, err = readSnapshot(ctx, tx, project, version)
			if err != nil {
				return result, err
			}
		}
		previous, err = readSnapshot(ctx, tx, project, version-1)
		if err == projects.ErrNotFound {
			// Only the current revision was available at migration time.
			previous = current
		} else if err != nil {
			return result, err
		}
		result.Updates = append(result.Updates, revisionUpdate(previous, current, labels[version]))
	}
	return result, nil
}

func revisionUpdate(previous, current snapshot, labels []label) update {
	if labels == nil {
		labels = []label{}
	}
	item := update{From: previous.version, To: current.version, Meta: metadata(current.revision),
		Labels: labels, Pathnames: []string{}, ProjectOps: []projectOperation{}}
	item.Meta.Start = previous.changed.UnixMilli()
	for _, change := range fileChanges(previous, current) {
		operation := &operationPath{Pathname: change.Pathname}
		switch change.Operation {
		case "edited":
			item.Pathnames = append(item.Pathnames, change.Pathname)
		case "removed":
			item.ProjectOps = append(item.ProjectOps, projectOperation{Remove: operation, At: previous.version})
		case "added":
			item.ProjectOps = append(item.ProjectOps, projectOperation{Add: operation, At: previous.version})
		case "renamed":
			operation.NewPathname = change.NewPathname
			item.ProjectOps = append(item.ProjectOps, projectOperation{Rename: operation, At: previous.version})
		}
	}
	return item
}

type rawChange struct {
	Operations []map[string]any `json:"operations"`
	Timestamp  string           `json:"timestamp"`
	Authors    []string         `json:"v2Authors,omitempty"`
	Origin     json.RawMessage  `json:"origin,omitempty"`
}

type rawChangesResponse struct {
	Changes  []rawChange `json:"changes"`
	HasMore  bool        `json:"hasMore"`
	nextFrom int64
}

func (s *Service) changesAfter(ctx context.Context, tx *sql.Tx, access projectAccess, from int64, limit int) (rawChangesResponse, error) {
	response := rawChangesResponse{Changes: []rawChange{}, nextFrom: from}
	first, err := readSnapshot(ctx, tx, access.id, from)
	if err != nil {
		return response, err
	}
	firstReviews, err := collab.ReadHistoryReviewRanges(ctx, tx, access.id, from, "")
	if err != nil {
		return response, err
	}
	versions, err := retainedVersions(ctx, tx, access.id, from, access.version, limit+1, false)
	if err != nil {
		return response, err
	}
	if len(versions) > limit {
		response.HasMore = true
		versions = versions[:limit]
	}
	for _, version := range versions {
		next, err := readSnapshot(ctx, tx, access.id, version)
		if err != nil {
			return response, err
		}
		nextReviews, err := collab.ReadHistoryReviewRanges(ctx, tx, access.id, version, "")
		if err != nil {
			return response, err
		}
		change, err := s.rawChange(ctx, tx, access.id, first, next, firstReviews, nextReviews)
		if err != nil {
			return response, err
		}
		response.Changes = append(response.Changes, change)
		first = next
		firstReviews = nextReviews
		response.nextFrom = next.version
	}
	return response, nil
}

func (s *Service) rawChange(ctx context.Context, tx *sql.Tx, project string, before, after snapshot,
	beforeReviews, afterReviews map[string]collab.HistoryReviewRanges,
) (rawChange, error) {
	change := rawChange{Operations: []map[string]any{}, Timestamp: timestamp(after.changed), Origin: after.origin}
	for _, author := range after.authors {
		if author != nil {
			change.Authors = append(change.Authors, author.ID)
		}
	}
	// Remove old paths first, then add new paths, so rename destination
	// collisions cannot prevent the browser snapshot from replaying a revision.
	for _, pathname := range slices.Sorted(maps.Keys(before.byPath)) {
		first := before.byPath[pathname]
		if first.kind == "folder" {
			continue
		}
		if last := after.byPath[pathname]; replaceFile(first, last, beforeReviews[first.id], afterReviews[last.id]) {
			change.Operations = append(change.Operations, map[string]any{"pathname": pathname, "newPathname": ""})
		}
	}
	for _, pathname := range slices.Sorted(maps.Keys(after.byPath)) {
		last := after.byPath[pathname]
		if last.kind == "folder" {
			continue
		}
		first := before.byPath[pathname]
		replace := replaceFile(first, last, beforeReviews[first.id], afterReviews[last.id])
		if replace {
			file, err := s.rawFile(ctx, tx, project, after, last, afterReviews[last.id])
			if err != nil {
				return change, err
			}
			change.Operations = append(change.Operations, map[string]any{"pathname": pathname, "file": file})
		} else if last.kind == "doc" && last.body != first.body {
			change.Operations = append(change.Operations, map[string]any{
				"pathname": pathname, "textOperation": textOperation(first.body, last.body),
			})
		}
		if !replace && fileMetadata(before, first) != fileMetadata(after, last) {
			change.Operations = append(change.Operations, map[string]any{"pathname": pathname, "metadata": fileMetadata(after, last)})
		}
	}
	return change, nil
}

func replaceFile(first, last entry, before, after collab.HistoryReviewRanges) bool {
	return first.id != last.id || (first.kind == "file" && (first.hash != last.hash || first.asset != last.asset || !sameLinkedReference(first.linked, last.linked))) ||
		(first.kind == "doc" && before.Since != after.Since)
}

type rawFileMetadata struct {
	Main             bool `json:"main,omitempty"`
	MainBibliography bool `json:"mainBibliography,omitempty"`
}

func fileMetadata(snapshot snapshot, file entry) rawFileMetadata {
	return rawFileMetadata{Main: file.id == snapshot.rootDocument, MainBibliography: file.id == snapshot.bibliography}
}

func (s *Service) rawFile(ctx context.Context, tx *sql.Tx, project string, snapshot snapshot, e entry, review collab.HistoryReviewRanges) (map[string]any, error) {
	if e.kind == "doc" {
		result := review.RawDocument(e.body)
		if meta := fileMetadata(snapshot, e); meta.Main || meta.MainBibliography {
			result["metadata"] = meta
		}
		return result, nil
	}
	result := map[string]any{"hash": e.hash, "byteLength": e.byteLength.Int64}
	if e.linked != nil {
		result["metadata"] = e.linked
	}
	if !e.byteLength.Valid || e.hash == "" {
		data, err := s.fileBytes(ctx, tx, project, e)
		if err != nil {
			return nil, err
		}
		result["hash"], result["byteLength"] = projects.GitBlobHash(data), len(data)
	}
	return result, nil
}
