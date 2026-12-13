package siteops

import (
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
)

const maintenanceMessage = "Syntrofic TeX is currently down for maintenance."

// Guard applies the original broad web maintenance gate. Its administrator
// sign-in path remains available so a persisted closure can be reversed.
func (s *Service) Guard(next http.Handler, callbackPath string, maintenancePage http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if maintenanceExempt(r, callbackPath) {
			next.ServeHTTP(w, r)
			return
		}
		open, err := s.EditorOpen(r.Context())
		if err != nil {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "site status is unavailable", http.StatusServiceUnavailable)
			return
		}
		if open {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		switch {
		case maintenanceJSON(r):
			_ = httpapp.WriteJSON(w, maintenanceStatus(r), map[string]string{"message": maintenanceMessage})
		case maintenancePage != nil:
			maintenancePage.ServeHTTP(w, r)
		default:
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.WriteHeader(maintenanceStatus(r))
			_, _ = io.WriteString(w, maintenanceMessage)
		}
	})
}

func maintenanceJSON(r *http.Request) bool {
	for raw := range strings.SplitSeq(r.Header.Get("Accept"), ",") {
		mediaType, params, err := mime.ParseMediaType(strings.TrimSpace(raw))
		if err != nil {
			continue
		}
		if q, ok := params["q"]; ok {
			if weight, err := strconv.ParseFloat(strings.TrimSpace(q), 64); err == nil && weight <= 0 {
				continue
			}
		}
		switch mediaType {
		case "application/json":
			return true
		case "text/html":
			return false
		}
	}
	contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return contentType == "application/json"
}

func maintenanceStatus(r *http.Request) int {
	if r.URL.Path == "/" {
		return http.StatusOK
	}
	return http.StatusServiceUnavailable
}

func maintenanceExempt(r *http.Request, callbackPath string) bool {
	path := r.URL.Path
	if path == callbackPath || path == "/status" || path == "/logout" ||
		path == "/admin" || strings.HasPrefix(path, "/admin/") || strings.HasPrefix(path, "/socket.io/") {
		return true
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		if path == "/login" {
			target, err := url.Parse(r.URL.Query().Get("redir"))
			return err == nil && !target.IsAbs() && target.Host == "" &&
				(target.Path == "/admin" || strings.HasPrefix(target.Path, "/admin/"))
		}
		for _, prefix := range []string{"/js/", "/stylesheets/", "/img/", "/images/", "/fonts/", "/static/", "/favicon"} {
			if strings.HasPrefix(path, prefix) {
				return true
			}
		}
		switch path {
		case "/mask-favicon.svg", "/apple-touch-icon.png", "/web.sitemanifest.json", "/sl-touch-icon-192x192.png":
			return true
		}
	}
	return false
}
