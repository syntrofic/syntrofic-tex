package projectmcp

import (
	"context"
	"errors"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/history"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

var (
	errHistoryRestricted = errors.New("You cannot see the history of this project")
	errLabelRestricted   = errors.New("You cannot save versions of this project")
	errRestoreRestricted = errors.New("You cannot edit this project")
)

type changeListInput struct {
	Before *int64 `json:"before,omitempty" jsonschema:"before returned by the previous call, for older changes."`
}

type historyDiffInput struct {
	From int64   `json:"fromVersion" jsonschema:"Starting version as returned by list_changes."`
	To   int64   `json:"toVersion" jsonschema:"Ending version as returned by list_changes."`
	Path *string `json:"path,omitempty" jsonschema:"Path of the file in the project; omit to compare the file trees."`
}

type createVersionInput struct {
	Comment string `json:"comment" jsonschema:"What the saved version is, for example Submitted draft."`
	Version *int64 `json:"version,omitempty" jsonschema:"Version returned by list_changes; defaults to the latest."`
}

type deleteVersionInput struct {
	ID string `json:"id" jsonschema:"ID returned by list_versions."`
}

type restoreFileVersionInput struct {
	Path    string `json:"path" jsonschema:"Path of the file in the project, for example sections/intro.tex."`
	Version int64  `json:"version" jsonschema:"A version returned by list_changes."`
}

type restoreProjectVersionInput struct {
	Version int64 `json:"version" jsonschema:"A version returned by list_changes."`
}

func (s *Service) addHistoryTools(server *mcp.Server) {
	addTool(server, "list_changes",
		"List the changes of the project, newest first, as the history panel, with timestamps, authors, paths, and version ranges. Pass the returned before to get older changes.",
		s.listChanges)
	addTool(server, "diff",
		"Compare two versions of the project. With a path, show a unified diff. Without a path, list files added, removed, edited or renamed.",
		s.diffVersions)
	addTool(server, "create_version",
		"Save a version in the project history with a comment, as Label this version in the history panel.",
		s.createVersion)
	addTool(server, "delete_version",
		"Delete a saved version label by ID. The changes stay. Only the owner can delete versions saved by others.",
		s.deleteVersion)
	addTool(server, "restore_file",
		"Restore a file to a version as a new change that can be undone. Use when the user asks to restore a file.",
		s.restoreFile)
	addTool(server, "restore_project",
		"Restore every file of the project to a version as a new change that can be undone. Use only when the user asks to restore the whole project.",
		s.restoreProject)
	addTool(server, "list_versions",
		"List the versions saved in the project history, with their comment and who saved them.",
		s.listVersions)
}

func versionAccess(a actor) history.VersionAccess {
	return history.VersionAccess{ProjectID: a.ProjectID, UserID: a.UserID, FullHistory: projects.FullProjectHistory || a.IsAdmin}
}

func (s *Service) listChanges(ctx context.Context, in changeListInput) (any, error) {
	a := requestActor(ctx)
	if a.Restricted {
		return nil, errHistoryRestricted
	}
	return s.history.ListChanges(ctx, versionAccess(a), in.Before)
}

func (s *Service) diffVersions(ctx context.Context, in historyDiffInput) (any, error) {
	a := requestActor(ctx)
	if a.Restricted {
		return nil, errHistoryRestricted
	}
	return s.history.CompareVersions(ctx, versionAccess(a), in.From, in.To, in.Path)
}

func (s *Service) readHistoricalFile(ctx context.Context, path string, version int64) (string, error) {
	a := requestActor(ctx)
	if a.Restricted {
		return "", errHistoryRestricted
	}
	return s.history.ReadFileAtVersion(ctx, versionAccess(a), path, version)
}

func (s *Service) listVersions(ctx context.Context, _ emptyInput) (any, error) {
	a := requestActor(ctx)
	if a.Restricted {
		return nil, errHistoryRestricted
	}
	return s.history.ListVersions(ctx, versionAccess(a))
}

func (s *Service) createVersion(ctx context.Context, in createVersionInput) (any, error) {
	a := requestActor(ctx)
	if a.Restricted {
		return nil, errLabelRestricted
	}
	return s.history.SaveVersion(ctx, versionAccess(a), in.Version, in.Comment)
}

func (s *Service) deleteVersion(ctx context.Context, in deleteVersionInput) (any, error) {
	a := requestActor(ctx)
	if a.Restricted {
		return nil, errLabelRestricted
	}
	if err := s.history.DeleteVersion(ctx, versionAccess(a), in.ID); err != nil {
		return nil, err
	}
	return "Deleted the version.", nil
}

func (s *Service) restoreFile(ctx context.Context, in restoreFileVersionInput) (any, error) {
	a := requestActor(ctx)
	if a.Restricted {
		return nil, errRestoreRestricted
	}
	if err := s.history.RestoreVersion(ctx, versionAccess(a), in.Version, &in.Path); err != nil {
		return nil, err
	}
	return fileMessage(a, fmt.Sprintf("Restored %s as it was at version %d", in.Path, in.Version)), nil
}

func (s *Service) restoreProject(ctx context.Context, in restoreProjectVersionInput) (any, error) {
	a := requestActor(ctx)
	if a.Restricted {
		return nil, errRestoreRestricted
	}
	if err := s.history.RestoreVersion(ctx, versionAccess(a), in.Version, nil); err != nil {
		return nil, err
	}
	return fileMessage(a, fmt.Sprintf("Restored the project as it was at version %d", in.Version)), nil
}
