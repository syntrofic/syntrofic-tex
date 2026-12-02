package httpapp

import (
	"crypto/subtle"
	"mime"
	"net/http"
)

const csrfFormLimit = 64 << 10

// ProtectSessionWrites enforces the upstream browser contracts for JSON
// requests and traditional forms. Session-free routes have their own
// authorization, such as the OIDC callback's state validation.
func ProtectSessionWrites(token func(*http.Request) string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expected := token(r)
		if expected == "" || r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}

		provided, ok := requestCSRFToken(w, r)
		if !ok || subtle.ConstantTimeCompare([]byte(expected), []byte(provided)) != 1 {
			http.Error(w, "invalid CSRF token", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func requestCSRFToken(w http.ResponseWriter, r *http.Request) (string, bool) {
	values := r.Header.Values("X-CSRF-Token")
	if len(values) != 0 {
		return values[0], len(values) == 1
	}
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType != "application/x-www-form-urlencoded" {
		return "", false
	}
	r.Body = http.MaxBytesReader(w, r.Body, csrfFormLimit)
	if err := r.ParseForm(); err != nil {
		return "", false
	}
	values = r.PostForm["_csrf"]
	if len(values) != 1 {
		return "", false
	}
	return values[0], true
}
