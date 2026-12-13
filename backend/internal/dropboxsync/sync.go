package dropboxsync

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"path"
	"slices"
	"strings"
	"unicode"

	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
	"github.com/syntrofic/syntrofic-tex/backend/internal/gitbridge"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

const maxRemoteTree = 200 << 20

type projectLink struct {
	FolderID, Name string
	Revision       int64
	Baseline       map[string]string
}

func (s *Service) syncAccount(ctx context.Context, userID string) error {
	eff, err := accountfeatures.ForUser(ctx, s.db, userID, accountfeatures.DefaultCompileTimeout)
	if err != nil {
		return err
	}
	if !eff.Dropbox {
		return projects.ErrForbidden
	}
	conn, err := s.access(ctx, userID)
	if err != nil {
		return err
	}
	local, err := s.projectList(ctx, userID)
	if err != nil {
		return err
	}
	mapped, err := s.projectLinks(ctx, userID)
	if err != nil {
		return err
	}
	remote, err := s.provider.list(ctx, conn.Token, "", false)
	if err != nil {
		return err
	}
	var problems error
	folders, byName := map[string]remoteEntry{}, map[string]remoteEntry{}
	for _, folder := range remote {
		if folder.Kind == "folder" && validFolder(folder) {
			folders[folder.ID], byName[strings.ToLower(folder.Name)] = folder, folder
		}
	}
	occupied := map[string]bool{}
	for _, link := range mapped {
		occupied[link.FolderID] = true
	}
	for _, entry := range local {
		if err := ctx.Err(); err != nil {
			return err
		}
		link, tracked := mapped[entry.ID]
		folder, exists := folders[link.FolderID]
		if tracked && !exists {
			problems = errors.Join(problems, s.removeMissingFolder(ctx, conn, entry, link))
			continue
		}
		if !tracked {
			folder = byName[strings.ToLower(entry.Name)]
			if occupied[folder.ID] {
				folder = remoteEntry{}
			}
			if folder.ID == "" {
				if !safePath(entry.Name) || strings.Contains(entry.Name, "/") {
					problems = errors.Join(problems, projects.ErrInvalid)
					continue
				}
				if err := lockAccount(ctx, s.db, conn); err != nil {
					return err
				}
				folder, err = s.provider.createFolder(ctx, conn.Token, "/"+entry.Name, true)
				if err != nil || !validFolder(folder) {
					problems = errors.Join(problems, err, errRemote)
					continue
				}
			}
			occupied[folder.ID] = true
		}
		problems = errors.Join(problems, s.syncProject(ctx, conn, entry, folder, link))
	}
	for _, folder := range folders {
		if !occupied[folder.ID] {
			problems = errors.Join(problems, s.importFolder(ctx, conn, folder))
		}
	}
	return problems
}

func (s *Service) projectLinks(ctx context.Context, userID string) (map[string]projectLink, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT project_id,folder_id,folder_name,revision,files FROM syntrofic_tex.dropbox_projects WHERE user_id=$1`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string]projectLink{}
	for rows.Next() {
		var projectID string
		var link projectLink
		var baseline []byte
		if err := rows.Scan(&projectID, &link.FolderID, &link.Name, &link.Revision, &baseline); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(baseline, &link.Baseline); err != nil {
			return nil, err
		}
		result[projectID] = link
	}
	return result, rows.Err()
}

func validFolder(folder remoteEntry) bool {
	return strings.HasPrefix(folder.ID, "id:") && len(folder.ID) <= 256 &&
		safePath(folder.Name) && !strings.Contains(folder.Name, "/") && folder.DisplayPath == "/"+folder.Name
}

func safePath(filename string) bool {
	if filename == "" || len(filename) > 4096 || strings.HasPrefix(filename, "/") ||
		path.Clean(filename) != filename || strings.Contains(filename, "\\") {
		return false
	}
	for _, component := range strings.Split(filename, "/") {
		if component == "." || component == ".." || strings.TrimSpace(component) == "" || len(component) > 255 ||
			strings.IndexFunc(component, unicode.IsControl) >= 0 {
			return false
		}
	}
	return true
}

func contentHash(content []byte) string {
	const size = 4 << 20
	outer := sha256.New()
	for len(content) != 0 {
		chunk := min(size, len(content))
		hash := sha256.Sum256(content[:chunk])
		_, _ = outer.Write(hash[:])
		content = content[chunk:]
	}
	return hex.EncodeToString(outer.Sum(nil))
}

func (s *Service) remoteFiles(ctx context.Context, token string, folder remoteEntry) (map[string]remoteEntry, error) {
	entries, err := s.provider.list(ctx, token, folder.ID, true)
	if err != nil {
		return nil, err
	}
	result := map[string]remoteEntry{}
	prefix := folder.DisplayPath + "/"
	var size int64
	for _, item := range entries {
		if item.Kind != "file" {
			continue
		}
		relative := strings.TrimPrefix(item.DisplayPath, prefix)
		// The provider must never steer a scoped project operation to a
		// different Dropbox folder, even through malformed listing metadata.
		if relative == item.DisplayPath || !safePath(relative) || len(item.Hash) != 64 || item.Revision == "" {
			return nil, errRemote
		}
		if item.Size < 0 || item.Size > maxFile || item.Size > maxRemoteTree-size {
			return nil, errLimit
		}
		size += item.Size
		item.Name = relative
		result[strings.ToLower(relative)] = item
	}
	return result, nil
}

func (s *Service) readRemote(ctx context.Context, token string, item remoteEntry) ([]byte, error) {
	content, err := s.provider.download(ctx, token, item.DisplayPath)
	if err != nil {
		return nil, err
	}
	if int64(len(content)) != item.Size || contentHash(content) != item.Hash {
		return nil, errFilesConflict
	}
	return content, nil
}

type localFile struct {
	projects.SnapshotFile
	Hash string
}

func (s *Service) syncProject(ctx context.Context, conn connection, entry project, folder remoteEntry, link projectLink) error {
	if err := lockAccount(ctx, s.db, conn); err != nil {
		return err
	}
	token := conn.Token
	snapshot, err := s.projects.Snapshot(ctx, conn.UserID, entry.ID)
	if err != nil {
		return err
	}
	remote, err := s.remoteFiles(ctx, token, folder)
	if err != nil {
		return err
	}
	local := map[string]localFile{}
	for _, file := range snapshot.Files {
		key := strings.ToLower(file.Path)
		if !safePath(file.Path) || local[key].Path != "" || len(file.Content) > maxFile {
			return projects.ErrInvalid
		}
		local[key] = localFile{SnapshotFile: file, Hash: contentHash(file.Content)}
	}
	writable := entry.Role == "owner" || entry.Role == "readAndWrite"
	keys := map[string]struct{}{}
	for key := range remote {
		keys[key] = struct{}{}
	}
	for key := range local {
		keys[key] = struct{}{}
	}
	next := make(map[string]string, len(keys))
	result := make([]gitbridge.File, 0, len(keys))
	var additions []localFile
	var deletions []remoteEntry
	apply := false
	// Plan the entire tree first. Conflicts keep both versions intact.
	for _, key := range slices.Sorted(maps.Keys(keys)) {
		left, right := local[key], remote[key]
		old := link.Baseline[key]
		if left.Hash != "" {
			next[key] = left.Hash
		}
		if left.Hash != right.Hash {
			switch {
			case old == "" && !writable && right.Hash != "":
				// A read-only collaborator's Dropbox edits stay in Dropbox.
			case left.Hash != old && right.Hash != old:
				return errFilesConflict
			case right.Hash != old && writable:
				apply = true
				if right.Hash != "" {
					content, err := s.readRemote(ctx, token, right)
					if err != nil {
						return err
					}
					result = append(result, gitbridge.File{Path: right.Name, Content: content})
					next[key] = right.Hash
				} else {
					delete(next, key)
				}
				continue
			case left.Hash != old:
				if left.Hash == "" {
					deletions = append(deletions, right)
				} else {
					additions = append(additions, left)
				}
			}
		}
		if left.Hash != "" {
			result = append(result, gitbridge.File{Path: left.Path, Content: left.Content})
		}
	}
	for _, target := range deletions {
		if err := lockAccount(ctx, s.db, conn); err != nil {
			return err
		}
		if err := s.provider.remove(ctx, token, target.DisplayPath, target.Revision); err != nil {
			return err
		}
	}
	created := map[string]bool{".": true}
	for _, file := range additions {
		if err := lockAccount(ctx, s.db, conn); err != nil {
			return err
		}
		name := file.Path
		remoteFile := remote[strings.ToLower(file.Path)]
		if remoteFile.Name != "" {
			name = remoteFile.Name
		}
		if err := s.ensureParents(ctx, token, folder.DisplayPath, path.Dir(name), created); err != nil {
			return err
		}
		stored, err := s.provider.upload(ctx, token, folder.DisplayPath+"/"+name, remoteFile.Revision, file.Content)
		if err != nil || stored.Hash != file.Hash {
			return errors.Join(err, errRemote)
		}
	}
	update := func(tx *sql.Tx, revision int64) error {
		if err := lockAccount(ctx, tx, conn); err != nil {
			return err
		}
		return recordLink(ctx, tx, conn.UserID, entry.ID, folder, revision, next)
	}
	if writable {
		if !apply {
			result = nil
		}
		return s.backend.SyncTree(ctx, entry.ID, conn.UserID, snapshot.Revision, result, "dropbox", update)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := update(tx, snapshot.Revision); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) ensureParents(ctx context.Context, token, folder, target string, created map[string]bool) error {
	if created[target] {
		return nil
	}
	if err := s.ensureParents(ctx, token, folder, path.Dir(target), created); err != nil {
		return err
	}
	_, err := s.provider.createFolder(ctx, token, folder+"/"+target, false)
	if err != nil && !pathError(err, "conflict/folder") {
		return err
	}
	created[target] = true
	return nil
}

func recordLink(ctx context.Context, db dbExecutor, userID, projectID string, folder remoteEntry, revision int64, files map[string]string) error {
	baseline, err := json.Marshal(files)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.dropbox_projects(user_id,project_id,folder_id,folder_name,revision,files)
		VALUES ($1,$2,$3,$4,$5,$6)
		ON CONFLICT (user_id,project_id) DO UPDATE
		  SET folder_id=excluded.folder_id,folder_name=excluded.folder_name,revision=excluded.revision,files=excluded.files`,
		userID, projectID, folder.ID, folder.Name, revision, baseline)
	return err
}

func (s *Service) importFolder(ctx context.Context, conn connection, folder remoteEntry) error {
	if err := lockAccount(ctx, s.db, conn); err != nil {
		return err
	}
	remote, err := s.remoteFiles(ctx, conn.Token, folder)
	if err != nil || len(remote) == 0 {
		return err
	}
	if len(remote) > 2000 {
		return errLimit
	}
	var totalDeclared int64
	for _, item := range remote {
		if item.Size < 0 || item.Size > maxFile || item.Size > maxFile-totalDeclared {
			return errLimit
		}
		totalDeclared += item.Size
	}
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	files := make(map[string]string, len(remote))
	for _, key := range slices.Sorted(maps.Keys(remote)) {
		item := remote[key]
		content, err := s.readRemote(ctx, conn.Token, item)
		if err != nil {
			return err
		}
		entry, err := writer.Create("dropbox-project/" + item.Name)
		if err != nil {
			return err
		}
		if _, err := entry.Write(content); err != nil {
			return err
		}
		if archive.Len() > maxFile {
			return errLimit
		}
		files[key] = item.Hash
	}
	if err := writer.Close(); err != nil {
		return err
	}
	_, err = s.backend.ImportRemoteZIP(ctx, conn.UserID, folder.Name, bytes.NewReader(archive.Bytes()), int64(archive.Len()),
		func(tx *sql.Tx, id string, revision int64) error {
			if err := lockAccount(ctx, tx, conn); err != nil {
				return err
			}
			return recordLink(ctx, tx, conn.UserID, id, folder, revision, files)
		})
	return err
}

func (s *Service) removeMissingFolder(ctx context.Context, conn connection, entry project, link projectLink) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockAccount(ctx, tx, conn); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		DELETE FROM syntrofic_tex.dropbox_projects WHERE user_id=$1 AND project_id=$2 AND folder_id=$3`,
		conn.UserID, entry.ID, link.FolderID)
	if err != nil {
		return err
	}
	if entry.Role == "owner" || entry.Role == "readAndWrite" {
		// Match the project-list trash behavior while retaining a recoverable
		// local copy. Only this Dropbox account's membership is affected.
		_, err = tx.ExecContext(ctx, `
			UPDATE syntrofic_tex.project_members SET trashed=true,archived=false
			 WHERE project_id=$1 AND user_id=$2 AND role IN ('owner','readAndWrite')`, entry.ID, conn.UserID)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}
