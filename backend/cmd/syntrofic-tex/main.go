package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/buildinfo"
	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/templates"
)

const usage = "usage: syntrofic-tex [serve|all|migrate|worker|version]"

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], logger)
	stop()
	if err != nil {
		logger.Error("command failed", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, logger *slog.Logger) error {
	command := "serve"
	switch len(args) {
	case 0:
	case 1:
		command = args[0]
	default:
		return errors.New(usage)
	}
	switch command {
	case "help", "-h", "--help":
		fmt.Println(usage)
		return nil
	case "version", "--version":
		fmt.Println(buildinfo.Revision)
		return nil
	case "serve", "all", "migrate", "worker":
	default:
		return errors.New(usage)
	}

	embedWorker := command == "all" || (command == "serve" && os.Getenv("SYNTROFIC_TEX_EMBED_WORKER") == "true")
	databaseURL := os.Getenv("SYNTROFIC_TEX_DATABASE_URL")
	if command != "serve" && databaseURL == "" {
		return fmt.Errorf("%s requires SYNTROFIC_TEX_DATABASE_URL", command)
	}
	if command == "serve" && embedWorker && databaseURL == "" {
		return errors.New("SYNTROFIC_TEX_EMBED_WORKER requires SYNTROFIC_TEX_DATABASE_URL")
	}

	var db *sql.DB
	if databaseURL != "" {
		var err error
		db, err = postgres.Open(databaseURL)
		if err != nil {
			return err
		}
		defer db.Close()
	}

	if command == "migrate" {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		if err := postgres.Migrate(ctx, db, logger); err != nil {
			return err
		}
		if err := templates.BackfillImageRefs(ctx, db); err != nil {
			return fmt.Errorf("backfill template image references: %w", err)
		}
		return compilejobs.Migrate(ctx, db)
	}
	if command == "worker" {
		return runWorker(ctx, db, logger)
	}

	address := os.Getenv("SYNTROFIC_TEX_ADDR")
	if address == "" {
		address = "127.0.0.1:8080"
	}
	var ping func(context.Context) error
	if db != nil {
		ping = db.PingContext
	}
	ctx = httpapp.WithConnTracker(ctx, httpapp.NewConnTracker())
	application, err := newProductWithWorker(ctx, db, embedWorker, logger)
	if err != nil {
		return err
	}
	if closer, ok := application.(io.Closer); ok {
		defer closer.Close()
	} else if embedWorker {
		stopWorker, err := startStandaloneWorker(ctx, db, logger)
		if err != nil {
			return err
		}
		defer stopWorker()
	}
	source, err := correspondingSource(buildinfo.Revision)
	if err != nil {
		return err
	}
	return httpapp.Serve(ctx, address, httpapp.NewHandler(ping, application, source), logger)
}

func correspondingSource(revision string) (http.Handler, error) {
	path := os.Getenv("SYNTROFIC_TEX_SOURCE_ARCHIVE")
	if path == "" {
		return httpapp.AbsentSourceOffer(), nil
	}
	return httpapp.OpenSourceOffer(path, revision)
}
