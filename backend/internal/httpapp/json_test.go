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

	defaultCapped := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"ok":"`+strings.Repeat("x", defaultMaxJSONBytes+64)+`"}`))
	if err := ReadJSON(httptest.NewRecorder(), defaultCapped, 0, &parsed); err == nil {
		t.Fatal("expected ReadJSON(maxBytes=0) to enforce default size cap")
	}

	badRec := httptest.NewRecorder()
	if err := WriteJSON(badRec, http.StatusOK, make(chan int)); err == nil {
		t.Fatal("expected WriteJSON to fail on unmarshalable value")
	}
	if badRec.Flushed {
		t.Fatal("WriteJSON committed HTTP response header on marshal failure")
	}

	type strictPayload struct {
		OK int `json:"ok"`
	}
	got, err := DecodeJSONStrict[strictPayload](httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"ok":7}`)), 1024)
	if err != nil || got.OK != 7 {
		t.Fatalf("DecodeJSONStrict valid failed: %+v err=%v", got, err)
	}
	if _, err := DecodeJSONStrict[strictPayload](httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"ok":7,"extra":1}`)), 1024); err == nil {
		t.Fatal("expected DecodeJSONStrict to reject unknown field")
	}
	gotLoose, err := DecodeJSON[strictPayload](httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"ok":8,"extra":1}`)), 1024)
	if err != nil || gotLoose.OK != 8 {
		t.Fatalf("DecodeJSON failed: %+v err=%v", gotLoose, err)
	}
}

func TestPublicOrigin(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"https://tex.example.com", "https://tex.example.com"},
		{"https://tex.example.com/", "https://tex.example.com"},
		{"https://tex.example.com:8443/", "https://tex.example.com:8443"},
		{"http://localhost:8080/", "http://localhost:8080"},
		{"http://LOCALHOST:8080/", "http://LOCALHOST:8080"},
		{"http://127.0.0.1:3000", "http://127.0.0.1:3000"},
		{"http://[::1]:3000/", "http://[::1]:3000"},
	} {
		got, err := PublicOrigin(tc.raw)
		if err != nil || got != tc.want {
			t.Fatalf("PublicOrigin(%q) = (%q, %v), want %q", tc.raw, got, err, tc.want)
		}
	}
	if _, err := PublicOrigin("http://tex.example.com"); !errors.Is(err, ErrInsecureOrigin) {
		t.Fatalf("expected ErrInsecureOrigin, got %v", err)
	}
	for _, bad := range []string{
		"https://tex.example.com/sub",
		"https://u@tex.example.com",
		"https://tex.example.com?a=1",
		"https://tex.example.com#",
		"https://tex.example.com:",
		"https://tex.example.com:0",
		"https://tex.example.com:99999",
		"https:opaque@example.com",
		"not-a-url",
	} {
		if _, err := PublicOrigin(bad); !errors.Is(err, ErrInvalidOrigin) {
			t.Fatalf("PublicOrigin(%q) = %v, want ErrInvalidOrigin", bad, err)
		}
	}
}

func TestClientIP(t *testing.T) {
	if got := ClientIP(nil); got != "" {
		t.Fatalf("ClientIP(nil) = %q", got)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.2:12345"
	req.Header.Add("X-Forwarded-For", "1.2.3.4")
	req.Header.Add("X-Forwarded-For", "198.51.100.77, 10.0.0.1")

	t.Setenv("SYNTROFIC_TEX_TRUST_PROXY", "")
	if got := ClientIP(req); got != "10.0.0.2" {
		t.Fatalf("untrusted proxy ClientIP = %q, want 10.0.0.2", got)
	}

	t.Setenv("SYNTROFIC_TEX_TRUST_PROXY", "true")
	if got := ClientIP(req); got != "198.51.100.77" {
		t.Fatalf("anti-spoof multi-header XFF ClientIP = %q, want 198.51.100.77", got)
	}

	badLeft := httptest.NewRequest(http.MethodGet, "/", nil)
	badLeft.RemoteAddr = "127.0.0.1:4444"
	badLeft.Header.Set("X-Forwarded-For", "not-an-ip, 203.0.113.42")
	if got := ClientIP(badLeft); got != "203.0.113.42" {
		t.Fatalf("malformed leftmost XFF ClientIP = %q, want 203.0.113.42", got)
	}

	realIPReq := httptest.NewRequest(http.MethodGet, "/", nil)
	realIPReq.RemoteAddr = "127.0.0.1:4444"
	realIPReq.Header.Set("X-Real-IP", "203.0.113.88")
	if got := ClientIP(realIPReq); got != "203.0.113.88" {
		t.Fatalf("X-Real-IP fallback = %q, want 203.0.113.88", got)
	}
}
