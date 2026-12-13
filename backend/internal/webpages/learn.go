package webpages

import (
	"errors"
	"net/http"
)

type learnPage struct {
	pageData
	Article LearnArticle
}

func (s *Service) RegisterLearn(mux *http.ServeMux, wiki *LearnWiki) error {
	member, err := loadTemplate(s.artifacts, "learn.gohtml", learnPage{})
	if err != nil {
		return err
	}
	guest, err := loadTemplate(s.artifacts, "learn-guest.gohtml", learnPage{})
	if err != nil {
		return err
	}
	s.wikiEnabled = true
	show := func(w http.ResponseWriter, r *http.Request) {
		article, err := wiki.Load(r.Context(), r.URL.Path)
		switch {
		case errors.Is(err, ErrLearnNotFound):
			http.NotFound(w, r)
			return
		case err != nil:
			http.Error(w, ErrLearnUnavailable.Error(), http.StatusServiceUnavailable)
			return
		}
		page, tmpl := s.publicPage(r), guest
		if _, signedIn := s.user(r); signedIn {
			var ok bool
			page, ok = s.sessionPage(w, r)
			if !ok {
				return
			}
			tmpl = member
		}
		page.WikiMediaOrigin = wiki.MediaOrigin()
		renderPage(w, tmpl, page, learnPage{pageData: page, Article: article}, false)
	}
	mux.HandleFunc("GET /learn", show)
	mux.HandleFunc("GET /learn/{article...}", show)
	return nil
}
