package remotesync

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/syntrofic/syntrofic-tex/backend/internal/gitbridge"
	"github.com/syntrofic/syntrofic-tex/backend/internal/integrations"
)

type importRequest struct {
	Name              string `json:"name"`
	FullName          string `json:"fullName"`
	DefaultBranchName string `json:"defaultBranchName"`
}

func (s *Service) importProject(ctx context.Context, p *provider, user string, input importRequest) (string, error) {
	if input.Name == "" || !validRepository(input.FullName) {
		return "", gitbridge.ErrInvalid
	}
	creds, err := s.credentials(ctx, p, user)
	if err != nil {
		return "", err
	}
	details, err := s.remoteDetails(ctx, p, creds.Token.AccessToken, input.FullName)
	if err != nil {
		return "", err
	}
	repo := details.normalized()
	if repo.DefaultBranchName == "" || input.DefaultBranchName != repo.DefaultBranchName || !validRepository(repo.FullName) {
		return "", gitbridge.ErrInvalid
	}
	remote, closeRepo, err := s.openRepo(ctx, p, creds, repo.FullName)
	if err != nil {
		return "", err
	}
	imported := false
	defer func() {
		cachePath := remote.path
		closeRepo()
		if !imported && cachePath != "" {
			if unlock, lockErr := s.lock(ctx, p.name, repo.FullName); lockErr == nil {
				var inUse bool
				_ = s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM syntrofic_tex.remote_git_projects WHERE provider=$1 AND repository=$2)`, p.name, repo.FullName).Scan(&inUse)
				if !inUse {
					_ = os.RemoveAll(cachePath)
				}
				unlock()
			}
		}
	}()
	head, err := remote.fetch(ctx, repo.DefaultBranchName)
	if err != nil {
		return "", err
	}
	files, err := remote.files(head)
	if err != nil {
		return "", err
	}
	archive, size, err := zipProject(files)
	if err != nil {
		return "", err
	}
	projectID, err := s.projects.ImportRemoteZIP(ctx, user, input.Name, archive, size, func(tx *sql.Tx, id string, revision int64) error {
		return saveLink(ctx, tx, p.name, id, linkState{Repository: repo.FullName, Branch: repo.DefaultBranchName, Commit: head.String(), Revision: revision, Status: "clean"}, true)
	})
	if err == nil {
		imported = true
	}
	return projectID, err
}

func (s *Service) permitted(ctx context.Context, p *provider, creds credential, repo string, allowEmpty bool) (bool, error) {
	details, err := s.remoteDetails(ctx, p, creds.Token.AccessToken, repo)
	if errors.Is(err, gitbridge.ErrForbidden) || errors.Is(err, errRemoteNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if p.name != GitLab && !details.Permissions.Push && !details.Permissions.Admin {
		return false, nil
	}
	if allowEmpty || p.name == GitHub || p.name == Gitea && details.Empty {
		return true, nil
	}
	var branch struct {
		CanPush     *bool `json:"can_push"`
		UserCanPush *bool `json:"user_can_push"`
	}
	endpoint := "/repos/" + repo + "/branches/" + url.PathEscape(details.Branch)
	if p.name == GitLab {
		endpoint = "/projects/" + url.PathEscape(repo) + "/repository/branches/" + url.PathEscape(details.Branch)
	}
	for attempt := 0; attempt < 4; attempt++ {
		err = s.api(ctx, p, creds.Token.AccessToken, http.MethodGet, endpoint, nil, &branch)
		if !errors.Is(err, errRemoteUnavailable) && !errors.Is(err, errRemoteNotFound) {
			break
		}
		// A provider can index the branch asynchronously after a Git push.
		if attempt < 3 {
			select {
			case <-ctx.Done():
				return false, ctx.Err()
			case <-time.After(time.Duration(attempt+1) * 100 * time.Millisecond):
			}
		}
	}
	if errors.Is(err, errRemoteNotFound) || errors.Is(err, gitbridge.ErrForbidden) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if branch.CanPush != nil {
		return *branch.CanPush, nil
	}
	return branch.UserCanPush != nil && *branch.UserCanPush, nil
}

func (s *Service) projectState(ctx context.Context, p *provider, project, user string) (linkState, error) {
	_, owner, err := s.projects.RemoteSyncOwner(ctx, project, user)
	if err != nil {
		return linkState{}, err
	}
	state, err := readLink(ctx, s.db, p.name, project)
	if errors.Is(err, errNotLinked) {
		return linkState{Status: "need-export", OwnerEmail: owner}, nil
	}
	if err != nil {
		return state, err
	}
	creds, err := s.credentials(ctx, p, user)
	if err != nil {
		return state, err
	}
	allowed, err := s.permitted(ctx, p, creds, state.Repository, state.Commit == "")
	if !allowed && err == nil {
		state.Status = "need-permission"
		state.OwnerEmail = owner
	}
	return state, err
}

func (s *Service) export(ctx context.Context, p *provider, project, user string, input exportRequest) error {
	owner, _, err := s.projects.RemoteSyncOwner(ctx, project, user)
	if err != nil {
		return err
	}
	if !owner {
		return gitbridge.ErrForbidden
	}
	unlock, err := s.lock(ctx, p.name, project)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := readLink(ctx, s.db, p.name, project); err == nil {
		return gitbridge.ErrConflict
	} else if !errors.Is(err, errNotLinked) {
		return err
	}
	snapshot, err := s.projects.Snapshot(ctx, project, user, true)
	if err != nil {
		return err
	}
	creds, err := s.credentials(ctx, p, user)
	if err != nil {
		return err
	}
	repo, err := s.createRemoteRepo(ctx, p, creds.Token.AccessToken, input)
	if err != nil {
		return err
	}
	state := linkState{Repository: repo.FullName, Branch: repo.DefaultBranchName, Status: "clean", Revision: snapshot.Revision}
	for attempt := 0; attempt < 3; attempt++ {
		err = s.projects.SyncTree(ctx, project, user, snapshot.Revision, nil, p.name, func(tx *sql.Tx, rev int64) error {
			state.Revision = rev
			return saveLink(ctx, tx, p.name, project, state, true)
		})
		if !errors.Is(err, gitbridge.ErrConflict) {
			break
		}
		snapshot, err = s.projects.Snapshot(ctx, project, user, true)
		if err != nil {
			return err
		}
		err = gitbridge.ErrConflict
	}
	if err != nil {
		return err
	}
	remote, closeRepo, err := s.openRepo(ctx, p, creds, state.Repository)
	if err != nil {
		return err
	}
	defer closeRepo()
	base := plumbing.ZeroHash
	if p.name == GitHub {
		base, err = remote.fetch(ctx, state.Branch)
		if err != nil && !errors.Is(err, errRemoteNotFound) {
			return err
		}
	}
	candidate, err := remote.create(snapshot.Files, base, snapshot, "Initial Overleaf import")
	if err != nil {
		return err
	}
	if err := remote.push(ctx, state.Branch, candidate, base); err != nil {
		return err
	}
	state.Commit = candidate.String()
	return s.finish(ctx, p, project, user, snapshot.Revision, nil, state)
}

type syncOverview struct {
	Commits        []gitCommit `json:"commits"`
	Diverged       bool        `json:"diverged"`
	ProjectUpdated bool        `json:"isProjectUpdated"`
}

func (s *Service) overview(ctx context.Context, p *provider, project, user string) (*syncOverview, error) {
	state, err := s.projectState(ctx, p, project, user)
	if err != nil {
		return nil, err
	}
	if state.Status == "need-export" {
		return nil, errNotLinked
	}
	if state.Status == "need-permission" {
		return nil, gitbridge.ErrForbidden
	}
	if state.Status == "conflict" {
		return nil, nil
	}
	snapshot, err := s.projects.Snapshot(ctx, project, user, true)
	if err != nil {
		return nil, err
	}
	creds, err := s.credentials(ctx, p, user)
	if err != nil {
		return nil, err
	}
	remote, closeRepo, err := s.openRepo(ctx, p, creds, state.Repository)
	if err != nil {
		return nil, err
	}
	defer closeRepo()
	head, err := remote.fetch(ctx, state.Branch)
	result := &syncOverview{Commits: []gitCommit{}, ProjectUpdated: snapshot.Revision != state.Revision || state.Commit == ""}
	if errors.Is(err, errRemoteNotFound) && state.Commit == "" {
		return result, nil
	}
	if err != nil {
		return nil, err
	}
	base := plumbing.NewHash(state.Commit)
	linked, err := remote.isAncestor(base, head)
	if err != nil {
		return nil, err
	}
	result.Diverged = !linked && state.Commit != ""
	if result.Diverged && state.Status == "clean" {
		_, err = s.db.ExecContext(ctx, `UPDATE syntrofic_tex.remote_git_projects SET merge_status='diverged' WHERE provider=$1 AND project_id=$2 AND merge_status='clean' AND sync_commit=$3`, p.name, project, state.Commit)
		if err != nil {
			return nil, err
		}
	}
	if linked || state.Commit == "" {
		result.Commits, err = remote.changes(base, head)
	}
	return result, err
}

func (s *Service) merge(ctx context.Context, p *provider, project, user, message string, resolved bool) (linkState, error) {
	if message == "" {
		message = "Updates from Overleaf"
	}
	if !validMessage(message) {
		return linkState{}, gitbridge.ErrInvalid
	}
	unlock, err := s.lock(ctx, p.name, project)
	if err != nil {
		return linkState{}, err
	}
	defer unlock()
	state, err := s.projectState(ctx, p, project, user)
	if err != nil {
		return state, err
	}
	if state.Status == "need-export" {
		return state, errNotLinked
	}
	if state.Status == "need-permission" {
		return state, gitbridge.ErrForbidden
	}
	creds, err := s.credentials(ctx, p, user)
	if err != nil {
		return state, err
	}
	snapshot, err := s.projects.Snapshot(ctx, project, user, true)
	if err != nil {
		return state, err
	}
	remote, closeRepo, err := s.openRepo(ctx, p, creds, state.Repository)
	if err != nil {
		return state, err
	}
	defer closeRepo()
	head, err := remote.fetch(ctx, state.Branch)
	if err != nil && !(state.Commit == "" && errors.Is(err, errRemoteNotFound)) {
		return state, err
	}
	var upstream []gitbridge.File
	if !head.IsZero() {
		upstream, err = remote.files(head)
		if err != nil {
			return state, err
		}
	}
	base := plumbing.NewHash(state.Commit)
	var resolvedBranch *string
	var resolvedTip plumbing.Hash
	if state.Status != "conflict" && resolved {
		return state, nil
	}
	if state.Status == "conflict" {
		if !resolved || state.ConflictBranch == nil {
			return state, nil
		}
		conflict := plumbing.NewHash(state.ConflictCommit)
		accepted, err := remote.isAncestor(conflict, head)
		if err != nil {
			return state, err
		}
		if !accepted {
			conflictFiles, err := remote.files(conflict)
			if err != nil {
				return state, err
			}
			accepted = integrations.SameTree(conflictFiles, upstream)
		}
		if !accepted {
			accepted, err = s.mergedPull(ctx, p, creds.Token.AccessToken, state)
			if err != nil {
				return state, err
			}
		}
		if accepted {
			base = conflict
			resolvedBranch, resolvedTip = state.ConflictBranch, conflict
		} else {
			_, err = remote.fetch(ctx, *state.ConflictBranch)
			if err == nil {
				return state, nil
			}
			if !errors.Is(err, errRemoteNotFound) {
				return state, err
			}
		}
	}
	var baseFiles []gitbridge.File
	if !base.IsZero() {
		baseFiles, err = remote.files(base)
		if err != nil {
			return state, errRemoteUnavailable
		}
	}
	linear := true
	if !base.IsZero() && !head.IsZero() {
		linear, err = remote.isAncestor(base, head)
		if err != nil {
			return state, err
		}
	}
	files, clean := integrations.MergeTree(baseFiles, snapshot.Files, upstream)
	if !clean {
		conflictBranch := "overleaf-" + time.Now().UTC().Format("2006-01-02-150405")
		branchFiles, branchParent := snapshot.Files, base
		if base.IsZero() || !linear {
			branchFiles, branchParent = integrations.ReplayProjectEdits(baseFiles, snapshot.Files, upstream), head
		}
		conflict, err := remote.create(branchFiles, branchParent, snapshot, message)
		if err != nil {
			return state, err
		}
		if err := remote.push(ctx, conflictBranch, conflict, plumbing.ZeroHash); err != nil {
			return state, err
		}
		state.Status, state.ConflictBranch, state.ConflictCommit, state.ConflictRevision = "conflict", &conflictBranch, conflict.String(), snapshot.Revision
		return state, s.finish(ctx, p, project, user, snapshot.Revision, nil, state)
	}
	if head.IsZero() || !integrations.SameTree(upstream, files) {
		var candidate plumbing.Hash
		if linear && !base.IsZero() && base != head && !integrations.SameTree(baseFiles, snapshot.Files) {
			local, err := remote.create(snapshot.Files, base, snapshot, message)
			if err != nil {
				return state, err
			}
			candidate, err = remote.createWithParents(files, []plumbing.Hash{head, local}, snapshot, "Merge Overleaf changes")
			if err != nil {
				return state, err
			}
		} else {
			candidate, err = remote.create(files, head, snapshot, message)
		}
		if err != nil {
			return state, err
		}
		if err := remote.push(ctx, state.Branch, candidate, head); err != nil {
			return state, err
		}
		head = candidate
	}
	if integrations.SameTree(snapshot.Files, files) {
		files = nil
	}
	state.Status, state.Commit, state.ConflictBranch, state.ConflictCommit, state.ConflictRevision = "clean", head.String(), nil, "", 0
	if err := s.finish(ctx, p, project, user, snapshot.Revision, files, state); err != nil {
		return state, err
	}
	if resolvedBranch != nil {
		remote.deleteBranch(ctx, *resolvedBranch, resolvedTip)
	}
	return state, nil
}

func (s *Service) finish(ctx context.Context, p *provider, project, user string, revision int64, files []gitbridge.File, state linkState) error {
	if files == nil {
		if _, _, err := s.projects.RemoteSyncOwner(ctx, project, user); err != nil {
			return err
		}
		if state.Status == "clean" {
			state.Revision = revision
		}
		return saveLink(ctx, s.db, p.name, project, state, false)
	}
	return s.projects.SyncTree(ctx, project, user, revision, files, p.name+"-sync", func(tx *sql.Tx, newRevision int64) error {
		if state.Status == "clean" {
			state.Revision = newRevision
		}
		return saveLink(ctx, tx, p.name, project, state, false)
	})
}
