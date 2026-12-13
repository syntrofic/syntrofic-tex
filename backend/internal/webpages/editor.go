package webpages

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"slices"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type editorPageData struct {
	pageData
	Project    projects.ProjectView
	DetachRole string
}

// RegisterEditor serves the original editor shell for an authorized project.
// Project and document updates continue through the independent real-time adapter.
func (s *Service) RegisterEditor(
	mux *http.ServeMux,
	open func(context.Context, string, string) (projects.ProjectView, error),
	recordActivity func(context.Context) error,
) error {
	if open == nil {
		return errors.New("editor page requires an authorized project opener")
	}
	editor, err := loadTemplate(s.artifacts, "editor.gohtml", editorPageData{})
	if err != nil {
		return err
	}
	guestEditor, err := loadTemplate(s.artifacts, "editor-guest.gohtml", editorPageData{})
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
	serve := func(detachRole string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			projectID := r.PathValue("projectID")
			guest, anonymous := auth.ProjectGuestFor(r.Context(), projectID)
			var page pageData
			var principal string
			templates := editor
			if anonymous {
				page = s.publicPage(r)
				principal = guest.UserID
				templates = guestEditor
			} else {
				var ok bool
				page, ok = s.sessionPage(w, r)
				if !ok {
					return
				}
				principal = page.User.ID
			}
			project, err := open(r.Context(), principal, projectID)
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
			if !anonymous && s.projectTags != nil {
				tags, err := s.projectTags(r.Context(), principal)
				if err != nil {
					http.Error(w, "Project tags are unavailable", http.StatusServiceUnavailable)
					return
				}
				for _, tag := range tags {
					if slices.Contains(tag.ProjectIDs, projectID) {
						page.ProjectTags = append(page.ProjectTags, tag)
					}
				}
			}
			if !anonymous && s.workbenchAccess != nil {
				page.AIAvailable, err = s.workbenchAccess(r.Context(), principal)
				if err != nil {
					http.Error(w, "AI settings are unavailable", http.StatusServiceUnavailable)
					return
				}
			}
			if !anonymous && s.symbolPalette != nil {
				page.SymbolPaletteAvailable, err = s.symbolPalette(r.Context(), principal)
				if err != nil {
					http.Error(w, "Symbol palette settings are unavailable", http.StatusServiceUnavailable)
					return
				}
			}
			if !anonymous && recordActivity != nil {
				_ = recordActivity(r.Context())
			}
			renderPage(w, templates, page, editorPageData{pageData: page, Project: project, DetachRole: detachRole}, true)
		}
	}
	for _, prefix := range []string{"/project", "/Project"} {
		mux.HandleFunc("GET "+prefix+"/{projectID}", serve(""))
		mux.HandleFunc("GET "+prefix+"/{projectID}/detacher", serve("detacher"))
		mux.HandleFunc("GET "+prefix+"/{projectID}/detached", serve("detached"))
	}
	return nil
}
