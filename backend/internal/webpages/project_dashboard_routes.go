package webpages

import (
	"encoding/hex"
	"net/http"
)

func (s *Service) registerProjectDashboards(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", s.showRoot)
	for _, route := range []string{
		"/project", "/project/owned", "/project/shared", "/project/archived",
		"/project/trashed", "/project/untagged",
	} {
		mux.HandleFunc("GET "+route, s.showProjectList)
	}
	// A literal /project/tags/{tag} would overlap /project/{id}/entities
	// and other two-segment project routes in net/http's ServeMux.
	mux.HandleFunc("GET /project/{section}/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		_, err := hex.DecodeString(id)
		if r.PathValue("section") != "tags" || len(id) != 24 || err != nil {
			http.NotFound(w, r)
			return
		}
		s.showProjectList(w, r)
	})
}
