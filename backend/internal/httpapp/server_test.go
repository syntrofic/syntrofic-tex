package httpapp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestProbeStatus(t *testing.T) {
	unavailable := func(context.Context) error { return errors.New("database is offline") }
	ready := func(ctx context.Context) error {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > readinessTimeout {
			return errors.New("readiness received a context without the expected deadline")
		}
		return nil
	}

	cases := []struct {
		name   string
		method string
		path   string
		ping   func(context.Context) error
		want   int
	}{
		{"live without a database", http.MethodGet, "/healthz", nil, http.StatusNoContent},
		{"live during a database outage", http.MethodGet, "/healthz", unavailable, http.StatusNoContent},
		{"not ready without a database", http.MethodGet, "/readyz", nil, http.StatusServiceUnavailable},
		{"not ready during a database outage", http.MethodGet, "/readyz", unavailable, http.StatusServiceUnavailable},
		{"ready with a reachable database", http.MethodGet, "/readyz", ready, http.StatusNoContent},
		{"readiness accepts HEAD", http.MethodHead, "/readyz", ready, http.StatusNoContent},
		{"readiness rejects writes", http.MethodPost, "/readyz", ready, http.StatusMethodNotAllowed},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			NewHandler(tc.ping, nil).ServeHTTP(response, httptest.NewRequest(tc.method, tc.path, nil))
			if response.Code != tc.want {
				t.Fatalf("got HTTP %d, want %d", response.Code, tc.want)
			}
			if tc.want != http.StatusMethodNotAllowed {
				if got := response.Header().Get("Cache-Control"); got != "no-store" {
					t.Errorf("Cache-Control = %q, want no-store", got)
				}
				if response.Body.Len() != 0 {
					t.Errorf("probe response should have no body, got %q", response.Body.String())
				}
			}
		})
	}
}
