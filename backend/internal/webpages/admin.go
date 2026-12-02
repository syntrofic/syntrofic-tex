package webpages

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
)

type AdminView struct {
	Result  any
	Options any
	Detail  any
}

type AdminPageLoader func(context.Context, string, string, url.Values) (AdminView, error)

type adminPageData struct {
	pageData
	AdminResult  any
	AdminOptions any
	AdminDetail  any
}

// RegisterAdminPages connects the pinned administrative pages to the
// same server-side permission check as their APIs.
func (s *Service) RegisterAdminPages(mux *http.ServeMux, isAdmin func(string) bool, load AdminPageLoader) error {
	if isAdmin == nil || load == nil {
		return errors.New("admin pages require authorization and page data")
	}
	s.isAdmin = isAdmin
	for _, view := range []struct {
		name, pattern string
	}{
		{"admin-site", "GET /admin"},
		{"admin-users", "GET /admin/user"},
		{"admin-user", "GET /admin/user/{userID}"},
		{"admin-projects", "GET /admin/project"},
		{"admin-project", "GET /admin/project/{projectID}"},
	} {
		pageTemplate, err := loadTemplate(s.artifacts, view.name+".gohtml", adminPageData{})
		if err != nil {
			return fmt.Errorf("load original %s page: %w", view.name, err)
		}
		mux.HandleFunc(view.pattern, func(w http.ResponseWriter, r *http.Request) {
			page, ok := s.sessionPage(w, r)
			if !ok {
				return
			}
			if !page.IsAdmin {
				http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
				return
			}
			resourceID := r.PathValue("userID")
			if resourceID == "" {
				resourceID = r.PathValue("projectID")
			}
			result, err := load(r.Context(), view.name, resourceID, r.URL.Query())
			switch {
			case errors.Is(err, fs.ErrNotExist):
				http.NotFound(w, r)
			case err != nil:
				http.Error(w, "Administration is unavailable", http.StatusServiceUnavailable)
			default:
				renderPage(w, pageTemplate, page, adminPageData{
					pageData: page, AdminResult: result.Result, AdminOptions: result.Options, AdminDetail: result.Detail,
				}, false)
			}
		})
	}
	return nil
}
