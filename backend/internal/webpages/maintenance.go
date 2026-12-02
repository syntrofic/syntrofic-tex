package webpages

import "net/http"

// MaintenancePage renders the pinned signed-in and public maintenance pages.
func (s *Service) MaintenancePage() (http.Handler, error) {
	signedIn, err := loadTemplate(s.artifacts, "closed.gohtml", pageData{})
	if err != nil {
		return nil, err
	}
	guest, err := loadTemplate(s.artifacts, "closed-guest.gohtml", pageData{})
	if err != nil {
		return nil, err
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status := http.StatusServiceUnavailable
		if r.URL.Path == "/" {
			status = http.StatusOK
		}
		if _, authenticated := s.user(r); !authenticated {
			page := s.publicPage(r)
			renderPageResponse(w, guest, page, page, false, status)
			return
		}
		if page, ok := s.sessionPage(w, r); ok {
			renderPageResponse(w, signedIn, page, page, false, status)
		}
	}), nil
}
