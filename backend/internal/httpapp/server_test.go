package httpapp

import (
	"context"
	"errors"
	"io"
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
			NewHandler(tc.ping, nil, nil).ServeHTTP(response, httptest.NewRequest(tc.method, tc.path, nil))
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

func TestSourceRoutesStayOutsideTheApplication(t *testing.T) {
	application := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})
	source := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, r.URL.Path)
	})

	configured := NewHandler(nil, application, source)
	for _, path := range []string{"/source.tar.gz", "/legal/source"} {
		response := httptest.NewRecorder()
		configured.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK || response.Body.String() != path {
			t.Fatalf("%s status %d body %q", path, response.Code, response.Body.String())
		}
	}
	post := httptest.NewRecorder()
	configured.ServeHTTP(post, httptest.NewRequest(http.MethodPost, "/source.tar.gz", nil))
	if post.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /source.tar.gz = %d, want 405", post.Code)
	}

	absent := NewHandler(nil, application, nil)
	missing := httptest.NewRecorder()
	absent.ServeHTTP(missing, httptest.NewRequest(http.MethodGet, "/source.tar.gz", nil))
	if missing.Code != http.StatusNotFound {
		t.Fatalf("unset /source.tar.gz = %d, want 404", missing.Code)
	}
	health := httptest.NewRecorder()
	absent.ServeHTTP(health, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if health.Code != http.StatusNoContent {
		t.Fatalf("health status %d", health.Code)
	}
}

func TestServeGracefulShutdownAndNilLogger(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- Serve(ctx, "127.0.0.1:0", NewHandler(func(context.Context) error { return nil }, nil, nil), nil)
	}()

	time.Sleep(30 * time.Millisecond)
	cancel()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Serve returned error on graceful shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not shut down after context cancellation")
	}
}
