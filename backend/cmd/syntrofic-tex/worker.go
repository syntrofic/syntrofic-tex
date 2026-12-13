package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"sync"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/texexec"
)

func openWorkerExecutor(ctx context.Context, projectService *projects.Service) (compilejobs.Executor, int, error) {
	concurrency := 2
	if value := os.Getenv("SYNTROFIC_TEX_COMPILE_CONCURRENCY"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 1 {
			return nil, 0, errors.New("SYNTROFIC_TEX_COMPILE_CONCURRENCY must be a positive integer")
		}
		concurrency = parsed
	}
	executor, err := texexec.New(os.Getenv("SYNTROFIC_TEX_DOCKER_SOCKET"))
	if err != nil {
		return nil, 0, err
	}
	executor.SetCompileProfiles(projectService.CompileProfiles())
	if err := executor.Check(ctx); err != nil {
		_ = executor.Close(context.Background())
		return nil, 0, fmt.Errorf("compile runtime unavailable: %w", err)
	}
	if pandocConversionsEnabled() {
		if err := executor.CheckPandoc(ctx); err != nil {
			_ = executor.Close(context.Background())
			return nil, 0, fmt.Errorf("document conversion runtime unavailable: %w", err)
		}
	}
	if pythonRunsEnabled() {
		if err := executor.CheckPython(ctx, os.Getenv("SYNTROFIC_TEX_PYTHON_IMAGE")); err != nil {
			_ = executor.Close(context.Background())
			return nil, 0, fmt.Errorf("Python runtime unavailable: %w", err)
		}
	}
	var selectedExecutor compilejobs.Executor = executor
	if image := os.Getenv("SYNTROFIC_TEX_POPPLER_IMAGE"); image != "" {
		withPreviews, err := executor.WithTemplatePreviews(ctx, image)
		if err != nil {
			_ = executor.Close(context.Background())
			return nil, 0, fmt.Errorf("template preview runtime unavailable: %w", err)
		}
		selectedExecutor = withPreviews
	}
	return selectedExecutor, concurrency, nil
}

func configureWorkerService(db *sql.DB, projectService *projects.Service) (*compilejobs.Service, error) {
	compilations, err := compilejobs.New(db, projectService)
	if err != nil {
		return nil, fmt.Errorf("configure compile worker: %w", err)
	}
	if pandocConversionsEnabled() {
		compilations.EnableDocumentConversions()
	}
	if pythonRunsEnabled() {
		compilations.EnablePython()
	}
	return compilations, nil
}

func runWorker(ctx context.Context, db *sql.DB, logger *slog.Logger) error {
	projectService, err := newProjects(db)
	if err != nil {
		return err
	}
	selectedExecutor, concurrency, err := openWorkerExecutor(ctx, projectService)
	if err != nil {
		return err
	}
	compilations, err := configureWorkerService(db, projectService)
	if err != nil {
		if closer, ok := selectedExecutor.(interface{ Close(context.Context) error }); ok {
			_ = closer.Close(context.Background())
		}
		return err
	}
	logger.Info("Go compile worker starting", "concurrency", concurrency)
	return compilations.RunWorker(ctx, selectedExecutor, concurrency)
}

func startStandaloneWorker(ctx context.Context, db *sql.DB, logger *slog.Logger) (func(), error) {
	projectService, err := newProjects(db)
	if err != nil {
		return nil, err
	}
	selectedExecutor, concurrency, err := openWorkerExecutor(ctx, projectService)
	if err != nil {
		return nil, err
	}
	compilations, err := configureWorkerService(db, projectService)
	if err != nil {
		if closer, ok := selectedExecutor.(interface{ Close(context.Context) error }); ok {
			_ = closer.Close(context.Background())
		}
		return nil, err
	}
	workerCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	if logger != nil {
		logger.Info("Go embedded compile worker starting", "concurrency", concurrency)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := compilations.RunWorker(workerCtx, selectedExecutor, concurrency); err != nil && workerCtx.Err() == nil && logger != nil {
			logger.Error("embedded compile worker failed", "error", err)
		}
	}()
	return func() {
		cancel()
		wg.Wait()
	}, nil
}

func pandocConversionsEnabled() bool {
	return os.Getenv("SYNTROFIC_TEX_ENABLE_PANDOC") == "true"
}

func pythonRunsEnabled() bool {
	return os.Getenv("SYNTROFIC_TEX_ENABLE_PYTHON") == "true"
}
