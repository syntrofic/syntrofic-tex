package httpapp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/connstats"
	"github.com/syntrofic/syntrofic-tex/backend/internal/sourceoffer"
)

const (
	readinessTimeout = 2 * time.Second
	shutdownTimeout  = 10 * time.Second
)

func NewHandler(ping func(context.Context) error, application http.Handler, source http.Handler) http.Handler {
	mux := http.NewServeMux()
	if source == nil {
		source = http.NotFoundHandler()
	}
	// Own every method so the application cannot answer these paths.
	mux.Handle(sourceoffer.ArchivePath, source)
	mux.Handle(sourceoffer.NoticePath, source)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		ctx, cancel := context.WithTimeout(r.Context(), readinessTimeout)
		defer cancel()
		if ping == nil || ping(ctx) != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	if application != nil {
		mux.Handle("/", application)
	}
	return mux
}

func Serve(ctx context.Context, address string, handler http.Handler, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", address)
	if err != nil {
		return fmt.Errorf("bind HTTP listener: %w", err)
	}
	defer listener.Close()

	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       time.Minute,
	}
	if stats := connstats.FromContext(ctx); stats != nil {
		server.ConnState = stats.ConnState
	}
	defer server.Close()

	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	logger.Info("HTTP server listening", "address", listener.Addr().String())

	select {
	case err := <-done:
		if !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve HTTP: %w", err)
		}
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shut down HTTP server: %w", err)
		}
	}
	return nil
}
