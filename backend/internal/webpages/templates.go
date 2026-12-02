package webpages

import (
	"errors"
	"html/template"
	"net/http"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/templates"
)

type templatePageData struct {
	pageData
	Title    string
	Category string
	Template templates.Details
}

func (s *Service) addTemplateGallery(page *pageData) {
	if s.templateGallery != nil {
		page.TemplateCategories = s.templateGallery.Categories()
		page.TemplateManager = s.templateGallery.CanManage(page.User.ID)
	}
}

// RegisterTemplates renders the original gallery, template detail and project
// creation pages. The forms and React pages use the gallery's normal routes.
func (s *Service) RegisterTemplates(mux *http.ServeMux, gallery *templates.Service) error {
	s.templateGallery = gallery
	type surfaces struct {
		member *template.Template
		guest  *template.Template
	}
	load := func(name string) (surfaces, error) {
		member, err := loadTemplate(s.artifacts, name+".gohtml", templatePageData{})
		if err != nil {
			return surfaces{}, err
		}
		guest, err := loadTemplate(s.artifacts, name+"-guest.gohtml", templatePageData{})
		return surfaces{member, guest}, err
	}
	categories, err := load("template-gallery")
	if err != nil {
		return err
	}
	details, err := load("template-details")
	if err != nil {
		return err
	}
	open, err := loadTemplate(s.artifacts, "template-open.gohtml", templatePageData{})
	if err != nil {
		return err
	}

	publicPage := func(w http.ResponseWriter, r *http.Request, surface surfaces) (pageData, *template.Template) {
		if user, ok := s.user(r); ok && user.ID != "" {
			page, ok := s.sessionPage(w, r)
			if !ok {
				return pageData{}, nil
			}
			return page, surface.member
		}
		return s.publicPage(r), surface.guest
	}
	showGallery := func(w http.ResponseWriter, r *http.Request) {
		page, tmpl := publicPage(w, r, categories)
		if tmpl == nil {
			return
		}
		slug := r.PathValue("category")
		categoryName := gallery.Category(slug)
		if categoryName == "" || slug == "all" {
			slug = ""
		}
		renderPage(w, tmpl, page, templatePageData{pageData: page, Title: categoryName, Category: slug}, false)
	}
	mux.HandleFunc("GET /templates", showGallery)
	mux.HandleFunc("GET /templates/{category}", showGallery)
	mux.HandleFunc("GET /template/{templateID}", func(w http.ResponseWriter, r *http.Request) {
		page, tmpl := publicPage(w, r, details)
		if tmpl == nil {
			return
		}
		item, err := gallery.Detail(r.Context(), page.User.ID, "_id", r.PathValue("templateID"))
		if !templatePageFound(w, r, err) {
			return
		}
		renderPage(w, tmpl, page, templatePageData{pageData: page, Template: item}, false)
	})
	mux.HandleFunc("GET /project/new/template/{$}", func(w http.ResponseWriter, r *http.Request) {
		page, ok := s.sessionPage(w, r)
		if !ok {
			return
		}
		query := r.URL.Query()
		item, err := gallery.Detail(r.Context(), page.User.ID, "_id", query.Get("id"))
		if !templatePageFound(w, r, err) {
			return
		}
		if item.Version != query.Get("version") {
			http.NotFound(w, r)
			return
		}
		renderPage(w, open, page, templatePageData{pageData: page, Template: item}, false)
	})
	return nil
}

func templatePageFound(w http.ResponseWriter, r *http.Request, err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, projects.ErrNotFound) {
		http.NotFound(w, r)
	} else {
		http.Error(w, "The template gallery is unavailable.", http.StatusServiceUnavailable)
	}
	return false
}
