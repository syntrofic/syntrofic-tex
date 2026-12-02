package history

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/texprofiles"
)

// VersionAccess identifies a project member and their history entitlement.
type VersionAccess struct {
	ProjectID     string
	UserID        string
	Administrator bool
}

type HistoryBatch struct {
	Changes []HistoryChange `json:"changes"`
	Before  *int64          `json:"before"`
	Note    string          `json:"note,omitempty"`
}

type HistoryChange struct {
	From           int64                  `json:"fromVersion"`
	To             int64                  `json:"toVersion"`
	Start          string                 `json:"start"`
	End            string                 `json:"end"`
	Authors        []*string              `json:"authors"`
	Files          []string               `json:"files"`
	FileOperations []historyFileOperation `json:"fileOperations"`
}

type historyFileOperation struct {
	Added   string `json:"added,omitempty"`
	Removed string `json:"removed,omitempty"`
	Renamed string `json:"renamed,omitempty"`
	To      string `json:"to,omitempty"`
}

type HistoryTreeChange struct {
	Path    string `json:"path"`
	Change  string `json:"change"`
	NewPath string `json:"newPath,omitempty"`
}

type SavedVersion struct {
	ID      string `json:"id"`
	Version int64  `json:"version"`
	Comment string `json:"comment"`
}

type VersionDetails struct {
	SavedVersion
	SavedBy   *string `json:"savedBy"`
	CreatedAt string  `json:"createdAt"`
}

func versionAuthor(author *user) *string {
	if author == nil || author.Email == "" {
		return nil
	}
	name := strings.TrimSpace(author.FirstName + " " + author.LastName)
	if name == "" {
		return &author.Email
	}
	output := name + " <" + author.Email + ">"
	return &output
}

func earliestVisibleVersion(ctx context.Context, tx *sql.Tx, access projectAccess, administrator bool) (int64, error) {
	if administrator {
		return 0, nil
	}
	features, err := accountfeatures.ForProject(ctx, tx, access.id, texprofiles.DefaultTimeoutSeconds)
	if err != nil || features.Versioning {
		return 0, err
	}
	var earliest int64
	err = tx.QueryRowContext(ctx, `
		WITH oldest_boundary AS (
			SELECT version FROM syntrofic_tex.history_revisions
			 WHERE project_id=$1 AND version>0 AND version<=$2 AND changed_at<CURRENT_TIMESTAMP-interval '24 hours'
			 ORDER BY version DESC LIMIT 1
		), first_visible AS (
			SELECT coalesce((SELECT min(version) FROM syntrofic_tex.history_revisions
			                  WHERE project_id=$1 AND version>o.version AND version<=$2),o.version) AS version
			  FROM oldest_boundary o
		)
		SELECT coalesce((SELECT coalesce((SELECT r.version FROM syntrofic_tex.history_revisions r
			                                   WHERE r.project_id=$1 AND r.version=f.version-1),f.version)
		                   FROM first_visible f),0)`, access.id, access.version).Scan(&earliest)
	return earliest, err
}

func checkVisibleVersions(ctx context.Context, tx *sql.Tx, access projectAccess, administrator bool, versions ...int64) error {
	for _, version := range versions {
		if version > access.version {
			return fmt.Errorf("Version %d not found, the latest is %d", version, access.version)
		}
		if version < 0 {
			return projects.ErrInvalid
		}
	}
	first, err := earliestVisibleVersion(ctx, tx, access, administrator)
	if err != nil {
		return err
	}
	for _, version := range versions {
		if version < first {
			return fmt.Errorf("Versions before %d are not available: the project owner does not have full project history", first)
		}
		if _, err := readRevision(ctx, tx, access.id, version); err != nil {
			if errors.Is(err, projects.ErrNotFound) {
				return fmt.Errorf("Version %d not found", version)
			}
			return err
		}
	}
	return nil
}

func (s *Service) ListChanges(ctx context.Context, caller VersionAccess, before *int64) (HistoryBatch, error) {
	result := HistoryBatch{Changes: []HistoryChange{}}
	tx, access, err := projectTransaction(ctx, s.db, caller.ProjectID, caller.UserID, false)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	latest := access.version
	if before != nil {
		if *before < 0 {
			return result, projects.ErrInvalid
		}
		latest = min(latest, *before)
	}
	earliest, err := earliestVisibleVersion(ctx, tx, access, caller.Administrator)
	if err != nil {
		return result, err
	}
	page, err := timeline(ctx, tx, access.id, latest, 10)
	if err != nil {
		return result, err
	}
	result.Before = page.Next
	for _, row := range page.Updates {
		if row.From >= earliest {
			result.Changes = append(result.Changes, toHistoryChange(row))
		} else {
			result.Before = nil
			result.Note = "Older changes are hidden: the project owner does not have full project history."
		}
	}
	return result, tx.Commit()
}

func toHistoryChange(row update) HistoryChange {
	const javascriptISO = "2006-01-02T15:04:05.000Z"
	item := HistoryChange{From: row.From, To: row.To,
		Start: time.UnixMilli(row.Meta.Start).UTC().Format(javascriptISO), End: time.UnixMilli(row.Meta.End).UTC().Format(javascriptISO),
		Authors: []*string{}, Files: row.Pathnames, FileOperations: []historyFileOperation{}}
	for _, author := range row.Meta.Users {
		item.Authors = append(item.Authors, versionAuthor(author))
	}
	for _, op := range row.ProjectOps {
		switch {
		case op.Add != nil:
			item.FileOperations = append(item.FileOperations, historyFileOperation{Added: op.Add.Pathname})
		case op.Remove != nil:
			item.FileOperations = append(item.FileOperations, historyFileOperation{Removed: op.Remove.Pathname})
		case op.Rename != nil:
			item.FileOperations = append(item.FileOperations, historyFileOperation{Renamed: op.Rename.Pathname, To: op.Rename.NewPathname})
		}
	}
	return item
}

func (s *Service) CompareVersions(ctx context.Context, caller VersionAccess, from, to int64, pathname *string) (any, error) {
	if from > to {
		return nil, errors.New("fromVersion must not be after toVersion")
	}
	tx, access, err := projectTransaction(ctx, s.db, caller.ProjectID, caller.UserID, false)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := checkVisibleVersions(ctx, tx, access, caller.Administrator, from, to); err != nil {
		return nil, err
	}
	if pathname != nil {
		return unifiedFileDiff(ctx, tx, access.id, *pathname, from, to)
	}
	old, err := readSnapshot(ctx, tx, access.id, from)
	if err != nil {
		return nil, err
	}
	current, err := readSnapshot(ctx, tx, access.id, to)
	if err != nil {
		return nil, err
	}
	changes, err := treeChanges(ctx, tx, access.id, old, current)
	if err != nil {
		return nil, err
	}
	result := []HistoryTreeChange{}
	for _, change := range changes {
		if change.Operation != "" {
			result = append(result, HistoryTreeChange{Path: change.Pathname, Change: change.Operation, NewPath: change.NewPathname})
		}
	}
	return result, tx.Commit()
}

func unifiedFileDiff(ctx context.Context, tx *sql.Tx, projectID, pathname string, from, to int64) (string, error) {
	if !validPath(pathname) {
		return "", projects.ErrInvalid
	}
	content, err := docDiff(ctx, tx, projectID, inputRange{Pathname: pathname, From: from, To: to})
	if errors.Is(err, projects.ErrNotFound) {
		return "", fmt.Errorf("%s not found at version %d", pathname, from)
	}
	if err != nil {
		return "", err
	}
	changes, ok := content.([]docChange)
	if !ok {
		return "", fmt.Errorf("%s is a binary file", pathname)
	}
	result := unifiedDiff(pathname, changes)
	if result == "" {
		result = fmt.Sprintf("%s did not change from version %d to %d.", pathname, from, to)
	}
	return result, tx.Commit()
}

func (s *Service) ReadFileAtVersion(ctx context.Context, caller VersionAccess, pathname string, version int64) (string, error) {
	if !validPath(pathname) {
		return "", projects.ErrInvalid
	}
	tx, access, err := projectTransaction(ctx, s.db, caller.ProjectID, caller.UserID, false)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if err := checkVisibleVersions(ctx, tx, access, caller.Administrator, version); err != nil {
		return "", err
	}
	snapshot, err := readSnapshot(ctx, tx, access.id, version)
	if err != nil {
		return "", err
	}
	file := snapshot.byPath[pathname]
	switch file.kind {
	case "doc":
		return file.body, tx.Commit()
	case "file":
		return "", fmt.Errorf("%s is a binary file", pathname)
	default:
		return "", fmt.Errorf("%s not found at version %d", pathname, version)
	}
}

func (s *Service) ListVersions(ctx context.Context, caller VersionAccess) ([]VersionDetails, error) {
	tx, access, err := projectTransaction(ctx, s.db, caller.ProjectID, caller.UserID, false)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	labels, err := readLabels(ctx, tx, access.id)
	if err != nil {
		return nil, err
	}
	result := make([]VersionDetails, 0, len(labels))
	for _, item := range labels {
		result = append(result, VersionDetails{
			SavedVersion: SavedVersion{item.ID, item.Version, item.Comment}, SavedBy: item.savedBy, CreatedAt: item.Created,
		})
	}
	return result, tx.Commit()
}

func (s *Service) SaveVersion(ctx context.Context, caller VersionAccess, requested *int64, comment string) (SavedVersion, error) {
	tx, access, err := projectTransaction(ctx, s.db, caller.ProjectID, caller.UserID, true)
	if err != nil {
		return SavedVersion{}, err
	}
	defer tx.Rollback()
	if !canReview(access.role) {
		return SavedVersion{}, errors.New("You cannot save versions of this project")
	}
	version := access.version
	if requested != nil {
		version = *requested
	}
	if err := checkVisibleVersions(ctx, tx, access, caller.Administrator, version); err != nil {
		return SavedVersion{}, err
	}
	item, err := insertLabel(ctx, tx, access, version, comment)
	return SavedVersion{item.ID, item.Version, item.Comment}, err
}

func (s *Service) DeleteVersion(ctx context.Context, caller VersionAccess, id string) error {
	tx, access, err := projectTransaction(ctx, s.db, caller.ProjectID, caller.UserID, true)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if !canReview(access.role) {
		return errors.New("You cannot save versions of this project")
	}
	err = removeLabel(ctx, tx, access, id)
	if errors.Is(err, projects.ErrNotFound) {
		return fmt.Errorf("Version %s not found, list_versions again", id)
	}
	if errors.Is(err, errLabelOwner) {
		return errors.New("You can only delete the versions you saved")
	}
	return err
}

func (s *Service) RestoreVersion(ctx context.Context, caller VersionAccess, version int64, pathname *string) error {
	if pathname != nil && !validPath(*pathname) {
		return projects.ErrInvalid
	}
	if projects, ok := s.attachments.(interface{ LockProjectEvents(string) func() }); ok {
		defer projects.LockProjectEvents(caller.ProjectID)()
	}
	tx, access, err := projectTransaction(ctx, s.db, caller.ProjectID, caller.UserID, true)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if !canWrite(access.role) {
		return errors.New("You cannot edit this project")
	}
	if err := checkVisibleVersions(ctx, tx, access, caller.Administrator, version); err != nil {
		return err
	}
	if pathname != nil {
		_, err := s.restoreFileVersion(ctx, tx, access, version, *pathname, false)
		return err
	}
	_, err = s.restoreProjectVersion(ctx, tx, access, version)
	return err
}
