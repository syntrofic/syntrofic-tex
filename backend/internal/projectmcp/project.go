package projectmcp

import (
	"context"
	"fmt"
	"path"
	"regexp"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

var spellCheckCodePattern = regexp.MustCompile(`^[a-z]{2,3}(?:_[A-Z]{2})?$`)

type settingsInput struct {
	Compiler           *string `json:"compiler,omitempty" jsonschema:"One of pdflatex, xelatex, lualatex, or latex"`
	Image              *string `json:"texLiveImage,omitempty" jsonschema:"An image name returned by get_settings"`
	MainDocument       *string `json:"mainDocument,omitempty" jsonschema:"Relative path to a project text file"`
	SpellCheckLanguage *string `json:"spellCheckLanguage,omitempty" jsonschema:"Editor language code or an empty string to disable"`
}

type projectSettings struct {
	Compiler           string        `json:"compiler"`
	Image              string        `json:"texLiveImage"`
	MainDocument       *string       `json:"mainDocument"`
	MainBibliography   *string       `json:"mainBibliography"`
	SpellCheckLanguage string        `json:"spellCheckLanguage"`
	AvailableImages    []imageOption `json:"availableTexLiveImages"`
}

type imageOption struct {
	Name        string `json:"imageName"`
	Description string `json:"imageDesc"`
}

func (s *Service) addProjectTools(server *mcp.Server) {
	addTool(server, "get_clone_info", "Get the private Git clone command for this project.",
		func(ctx context.Context, _ emptyInput) (any, error) {
			a := requestActor(ctx)
			return fmt.Sprintf("git clone %s/git/%s\n\nUse the username git and a Git personal access token from your account.", a.Origin, a.ProjectID), nil
		})
	addTool(server, "get_settings", "Read the project's compilation, root file and spell check settings.",
		func(ctx context.Context, _ emptyInput) (any, error) {
			a := requestActor(ctx)
			project, err := s.projects.OpenProject(ctx, a.UserID, a.ProjectID)
			if err != nil {
				return nil, err
			}
			options := s.projects.CompileProfiles().Options()
			images := make([]imageOption, 0, len(options))
			for _, option := range options {
				images = append(images, imageOption{Name: option.Name, Description: option.Description})
			}
			return projectSettings{
				Compiler: project.Compiler, Image: project.ImageName,
				MainDocument:       documentPath(project.RootFolder, "", project.RootDocID),
				MainBibliography:   documentPath(project.RootFolder, "", project.MainBibliographyDocID),
				SpellCheckLanguage: project.SpellCheckLanguage, AvailableImages: images,
			}, nil
		})
	addTool(server, "update_settings", "Change the compiler, TeX Live image, root document or spell check language.",
		func(ctx context.Context, args settingsInput) (any, error) {
			return s.updateProjectSettings(ctx, requestActor(ctx), args)
		})
}

func (s *Service) updateProjectSettings(ctx context.Context, a actor, args settingsInput) (string, error) {
	if a.Role != "owner" && a.Role != "readAndWrite" {
		return "", projects.ErrForbidden
	}
	if args.SpellCheckLanguage != nil && *args.SpellCheckLanguage != "" && !validSpellCheckLanguage(*args.SpellCheckLanguage) {
		return "", projects.ErrInvalid
	}
	if args == (settingsInput{}) {
		return "Settings updated.", nil
	}
	return "Settings updated.", s.projects.SetEditorSettings(ctx, a.UserID, a.ProjectID, args.Compiler, args.Image, args.MainDocument, args.SpellCheckLanguage)
}

func validSpellCheckLanguage(code string) bool {
	return spellCheckCodePattern.MatchString(code)
}

func documentPath(folders []projects.Folder, prefix string, id *string) *string {
	if id == nil {
		return nil
	}
	for _, folder := range folders {
		location := path.Join(prefix, folder.Name)
		if prefix == "" && folder.Name == "rootFolder" {
			location = "."
		}
		for _, doc := range folder.Docs {
			if doc.ID == *id {
				file := path.Join(location, doc.Name)
				return &file
			}
		}
		if file := documentPath(folder.Folders, location, id); file != nil {
			return file
		}
	}
	return nil
}
