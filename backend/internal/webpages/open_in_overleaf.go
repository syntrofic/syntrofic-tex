package webpages

import (
	"html/template"
	"net/http"

	"github.com/syntrofic/syntrofic-tex/backend/internal/openin"
)

type openInPage struct {
	pageData
	BaseURL      string
	DemoZIP      string
	Message      string
	Confirmation string
}

func (s *Service) RegisterOpenInOverleaf(mux *http.ServeMux, prefill *openin.Service) error {
	demo, err := openin.DemoArchive()
	if err != nil {
		return err
	}
	type publicSurface struct {
		member, guest *template.Template
	}
	load := func(name string) (publicSurface, error) {
		member, err := loadTemplate(s.artifacts, name+".gohtml", openInPage{})
		if err != nil {
			return publicSurface{}, err
		}
		guest, err := loadTemplate(s.artifacts, name+"-guest.gohtml", openInPage{})
		return publicSurface{member, guest}, err
	}
	devs, err := load("open-in-devs")
	if err != nil {
		return err
	}
	failure, err := load("open-in-error")
	if err != nil {
		return err
	}
	confirm, err := loadTemplate(s.artifacts, "open-in-confirm.gohtml", openInPage{})
	if err != nil {
		return err
	}

	renderPublic := func(w http.ResponseWriter, r *http.Request, surface publicSurface, status int, data openInPage) {
		tmpl := surface.guest
		page := s.publicPage(r)
		if user, ok := s.user(r); ok && user.ID != "" {
			var initialized bool
			page, initialized = s.sessionPage(w, r)
			if !initialized {
				return
			}
			tmpl = surface.member
		}
		data.pageData = page
		renderPageResponse(w, tmpl, page, data, false, status)
	}
	mux.HandleFunc("GET /devs", func(w http.ResponseWriter, r *http.Request) {
		data := openInPage{BaseURL: prefill.PublicOrigin(r), DemoZIP: demo}
		renderPublic(w, r, devs, http.StatusOK, data)
	})
	prefill.SetRenderer(func(w http.ResponseWriter, r *http.Request, status int, message, token string) {
		data := openInPage{Message: message, Confirmation: token}
		if token == "" {
			renderPublic(w, r, failure, status, data)
			return
		}
		page, ok := s.sessionPage(w, r)
		if !ok {
			return
		}
		data.pageData = page
		renderPageResponse(w, confirm, page, data, false, status)
	})
	return nil
}
