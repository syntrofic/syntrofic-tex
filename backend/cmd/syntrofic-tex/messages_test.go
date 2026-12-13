package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/siteops"
)

func TestTelemetryAndEditingSessionBoundsAndAuth(t *testing.T) {
	mux := http.NewServeMux()
	userID := func(r *http.Request) (string, bool) {
		u := r.Header.Get("X-Test-User")
		return u, u != ""
	}
	siteops.New(nil).RegisterSystemRoutes(mux, userID)
	iam.RegisterFeatureRoutes(mux, nil, userID, map[string]bool{}, func(context.Context, string) (bool, error) { return false, nil })

	res := httptest.NewRecorder()
	mux.ServeHTTP(res, httptest.NewRequest(http.MethodPost, "/error/client", strings.NewReader(`{"msg":"ok"}`)))
	if res.Code != http.StatusNoContent {
		t.Fatalf("POST /error/client status = %d, want 204", res.Code)
	}

	oversized := strings.Repeat("a", (64<<10)+1)
	res = httptest.NewRecorder()
	mux.ServeHTTP(res, httptest.NewRequest(http.MethodPost, "/error/client", strings.NewReader(oversized)))
	if res.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized POST /error/client status = %d, want 413", res.Code)
	}

	res = httptest.NewRecorder()
	mux.ServeHTTP(res, httptest.NewRequest(http.MethodPut, "/editingSession/p1", strings.NewReader("{}")))
	if res.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous PUT /editingSession status = %d, want 401", res.Code)
	}

	authed := httptest.NewRequest(http.MethodPut, "/editingSession/p1", strings.NewReader("{}"))
	authed.Header.Set("X-Test-User", "u1")
	res = httptest.NewRecorder()
	mux.ServeHTTP(res, authed)
	if res.Code != http.StatusAccepted {
		t.Fatalf("authenticated PUT /editingSession status = %d, want 202", res.Code)
	}

	authedBig := httptest.NewRequest(http.MethodPut, "/editingSession/p1", strings.NewReader(oversized))
	authedBig.Header.Set("X-Test-User", "u1")
	res = httptest.NewRecorder()
	mux.ServeHTTP(res, authedBig)
	if res.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized PUT /editingSession status = %d, want 413", res.Code)
	}
}
