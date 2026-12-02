package webpages

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type editorPageData struct {
	pageData
	Project projects.ProjectView
}

// RegisterEditor serves the original editor shell for an authorized project.
// Project and document updates continue through the independent real-time adapter.
func (s *Service) RegisterEditor(
	mux *http.ServeMux,
	open func(context.Context, string, string) (projects.ProjectView, error),
) error {
	if open == nil {
		return errors.New("editor page requires an authorized project opener")
	}
	editor, err := loadTemplate(s.artifacts, "editor.gohtml", editorPageData{})
	if err != nil {
		return err
	}
	const socketAsset = "socket.io/socket.io.js"
	info, err := fs.Stat(s.public, socketAsset)
	if err != nil {
		return fmt.Errorf("load frontend socket client: %w", err)
	}
	if !info.Mode().IsRegular() {
		return errors.New("frontend socket client must be a file")
	}
	mux.Handle("GET /"+socketAsset, s.assetHandler())
	mux.HandleFunc("GET /project/{projectID}", func(w http.ResponseWriter, r *http.Request) {
		page, ok := s.sessionPage(w, r)
		if !ok {
			return
		}
		project, err := open(r.Context(), page.User.ID, r.PathValue("projectID"))
		switch {
		case errors.Is(err, projects.ErrNotFound), errors.Is(err, projects.ErrInvalid):
			http.NotFound(w, r)
			return
		case errors.Is(err, projects.ErrForbidden):
			http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
			return
		case err != nil:
			http.Error(w, "Project page is unavailable", http.StatusInternalServerError)
			return
		}
		renderPage(w, editor, page, editorPageData{pageData: page, Project: project}, true)
	})
	return nil
}
