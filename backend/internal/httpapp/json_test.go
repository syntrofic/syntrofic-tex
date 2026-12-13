package httpapp

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWriteAndReadJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	if err := WriteJSON(rec, http.StatusCreated, map[string]int{"ok": 1}); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusCreated || rec.Header().Get("Content-Type") != "application/json" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("unexpected response headers/code: %d %v", rec.Code, rec.Header())
	}

	var parsed map[string]int
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"ok":2}`))
	if err := ReadJSON(httptest.NewRecorder(), req, 1024, &parsed); err != nil || parsed["ok"] != 2 {
		t.Fatalf("ReadJSON failed: %v %+v", err, parsed)
	}

	trailing := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"ok":2}{}`))
	if err := ReadJSON(httptest.NewRecorder(), trailing, 1024, &parsed); err == nil {
		t.Fatal("expected trailing JSON error")
	}

	huge := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"ok":"`+strings.Repeat("x", 100)+`"}`))
	if err := ReadJSON(httptest.NewRecorder(), huge, 32, &parsed); err == nil {
		t.Fatal("expected oversized JSON error")
	}
}

func TestPublicOrigin(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"https://tex.example.com", "https://tex.example.com"},
		{"https://tex.example.com/", "https://tex.example.com"},
		{"http://localhost:8080/", "http://localhost:8080"},
		{"http://127.0.0.1:3000", "http://127.0.0.1:3000"},
	} {
		got, err := PublicOrigin(tc.raw)
		if err != nil || got != tc.want {
			t.Fatalf("PublicOrigin(%q) = (%q, %v), want %q", tc.raw, got, err, tc.want)
		}
	}
	if _, err := PublicOrigin("http://tex.example.com"); !errors.Is(err, ErrInsecureOrigin) {
		t.Fatalf("expected ErrInsecureOrigin, got %v", err)
	}
	for _, bad := range []string{"https://tex.example.com/sub", "https://u@tex.example.com", "https://tex.example.com?a=1", "not-a-url"} {
		if _, err := PublicOrigin(bad); !errors.Is(err, ErrInvalidOrigin) {
			t.Fatalf("PublicOrigin(%q) = %v, want ErrInvalidOrigin", bad, err)
		}
	}
}
