package projectmcp

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type listingEntry struct {
	Path string `json:"path"`
	Type string `json:"type"`
}

type projectPathInput struct {
	Path string `json:"path" jsonschema:"Path relative to the project root"`
}

type readFileInput struct {
	Path    string `json:"path" jsonschema:"Path relative to the project root"`
	Version *int64 `json:"version,omitempty" jsonschema:"Project history version. Omit to read current text."`
}

type editFileInput struct {
	Path         string `json:"path" jsonschema:"Path relative to the project root"`
	OldString    string `json:"oldString" jsonschema:"Text that occurs exactly once"`
	NewString    string `json:"newString" jsonschema:"Text to substitute"`
	TrackChanges bool   `json:"trackChanges,omitempty"`
}

type writeFileInput struct {
	Path         string `json:"path" jsonschema:"Path relative to the project root"`
	Content      string `json:"content" jsonschema:"Complete text for the file"`
	TrackChanges bool   `json:"trackChanges,omitempty"`
}

type moveFileInput struct {
	Path    string `json:"path" jsonschema:"Current path relative to the project root"`
	NewPath string `json:"newPath" jsonschema:"New path relative to the project root"`
}

func (s *Service) addFileTools(server *mcp.Server) {
	addTool(server, "list_files", "List the project's text and binary files.", s.listFiles)
	addTool(server, "read_file", "Read the latest text or the text at a project history version.", s.readFile)
	addTool(server, "edit_file", "Replace one unique occurrence in a live project document.", s.editFile)
	addTool(server, "write_file", "Create a text file or replace its contents. Create missing parent folders as needed.", s.writeFile)
	addTool(server, "move_file", "Move a file or folder to a new path in the same project.", s.moveFile)
	addTool(server, "delete_file", "Delete a file or folder from the project.", s.deleteFile)
	addTool(server, "create_folder", "Create a folder and any missing parents.", s.createFolder)
}

func (s *Service) listFiles(ctx context.Context, _ emptyInput) (any, error) {
	a := requestActor(ctx)
	project, err := s.projects.OpenProject(ctx, a.UserID, a.ProjectID)
	if err != nil {
		return nil, err
	}
	docs, files := []listingEntry{}, []listingEntry{}
	var walk func(projects.Folder, string)
	walk = func(folder projects.Folder, prefix string) {
		for _, doc := range folder.Docs {
			docs = append(docs, listingEntry{path.Join(prefix, doc.Name), "doc"})
		}
		for _, file := range folder.Files {
			files = append(files, listingEntry{path.Join(prefix, file.Name), "file"})
		}
		for _, child := range folder.Folders {
			walk(child, path.Join(prefix, child.Name))
		}
	}
	for _, root := range project.RootFolder {
		walk(root, "")
	}
	return append(docs, files...), nil
}

func (s *Service) readFile(ctx context.Context, args readFileInput) (any, error) {
	if args.Version != nil {
		return s.readHistoricalFile(ctx, args.Path, *args.Version)
	}
	a := requestActor(ctx)
	return s.projects.ReadTextAtPath(ctx, a.UserID, a.ProjectID, args.Path)
}

func (s *Service) editFile(ctx context.Context, args editFileInput) (any, error) {
	if args.OldString == "" {
		return nil, projects.ErrInvalid
	}
	a := requestActor(ctx)
	err := s.projects.WriteTextAtPath(ctx, a.UserID, a.ProjectID, args.Path, false, args.TrackChanges,
		func(before string) (string, error) {
			switch count := strings.Count(before, args.OldString); count {
			case 0:
				return "", fmt.Errorf("oldString not found in %s, read_file again", args.Path)
			case 1:
				return strings.Replace(before, args.OldString, args.NewString, 1), nil
			default:
				return "", fmt.Errorf("oldString appears %d times in %s, add context", count, args.Path)
			}
		}, s.documents.EditDocumentInTx)
	return fileMessage(a, "Edited "+args.Path), err
}

func (s *Service) writeFile(ctx context.Context, args writeFileInput) (any, error) {
	a := requestActor(ctx)
	err := s.projects.WriteTextAtPath(ctx, a.UserID, a.ProjectID, args.Path, true, args.TrackChanges,
		func(string) (string, error) { return args.Content, nil }, s.documents.EditDocumentInTx)
	return fileMessage(a, "Wrote "+args.Path), err
}

func (s *Service) moveFile(ctx context.Context, args moveFileInput) (any, error) {
	a := requestActor(ctx)
	return fileMessage(a, "Moved "+args.Path+" to "+args.NewPath), s.projects.MoveEntryAtPath(ctx, a.UserID, a.ProjectID, args.Path, args.NewPath)
}

func (s *Service) deleteFile(ctx context.Context, args projectPathInput) (any, error) {
	a := requestActor(ctx)
	return fileMessage(a, "Deleted "+args.Path), s.projects.DeleteEntryAtPath(ctx, a.UserID, a.ProjectID, args.Path)
}

func (s *Service) createFolder(ctx context.Context, args projectPathInput) (any, error) {
	a := requestActor(ctx)
	return fileMessage(a, "Created "+args.Path), s.projects.MakeFolderAtPath(ctx, a.UserID, a.ProjectID, args.Path)
}

func fileMessage(a actor, status string) string {
	return fmt.Sprintf("%s. If you cloned the project, git pull in ./%s/ once this series of edits is done.", status, a.ProjectID)
}
