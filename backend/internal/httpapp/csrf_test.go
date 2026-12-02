package httpapp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProtectSessionWrites(t *testing.T) {
	tests := []struct {
		name, method, target, contentType, body, session string
		headers                                          []string
		want                                             int
	}{
		{"upstream JSON header", "POST", "/api/project", "application/json", "{}", "abc", []string{"abc"}, 204},
		{"upstream logout form", "POST", "/logout", "application/x-www-form-urlencoded", "_csrf=abc", "abc", nil, 204},
		{"unrelated session", "POST", "/project/new", "", "", "abc", []string{"other"}, 403},
		{"duplicate headers", "POST", "/project/new", "", "", "abc", []string{"abc", "abc"}, 403},
		{"query string token", "POST", "/logout?_csrf=abc", "application/x-www-form-urlencoded", "", "abc", nil, 403},
		{"duplicate form tokens", "POST", "/logout", "application/x-www-form-urlencoded", "_csrf=abc&_csrf=abc", "abc", nil, 403},
		{"oversize form", "POST", "/logout", "application/x-www-form-urlencoded", "_csrf=abc&padding=" + strings.Repeat("x", csrfFormLimit), "abc", nil, 403},
		{"public callback", "GET", "/auth/callback", "", "", "", nil, 204},
		{"safe authenticated request", "GET", "/project", "", "", "abc", nil, 204},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			handler := ProtectSessionWrites(func(*http.Request) string { return test.session }, http.HandlerFunc(
				func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
			req := httptest.NewRequest(test.method, test.target, strings.NewReader(test.body))
			req.Header.Set("Content-Type", test.contentType)
			for _, value := range test.headers {
				req.Header.Add("X-CSRF-Token", value)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != test.want {
				t.Fatalf("status = %d, want %d", rec.Code, test.want)
			}
		})
	}
}
