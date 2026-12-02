package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/texexec"
)

func runWorker(ctx context.Context, db *sql.DB, logger *slog.Logger) error {
	concurrency := 2
	if value := os.Getenv("SYNTROFIC_TEX_COMPILE_CONCURRENCY"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 1 {
			return errors.New("SYNTROFIC_TEX_COMPILE_CONCURRENCY must be a positive integer")
		}
		concurrency = parsed
	}
	executor, err := texexec.New(os.Getenv("SYNTROFIC_TEX_DOCKER_SOCKET"))
	if err != nil {
		return err
	}
	projectService, err := newProjects(db)
	if err != nil {
		return err
	}
	executor.SetCompileProfiles(projectService.CompileProfiles())
	if err := executor.Check(ctx); err != nil {
		return fmt.Errorf("compile runtime unavailable: %w", err)
	}
	if pandocConversionsEnabled() {
		if err := executor.CheckPandoc(ctx); err != nil {
			return fmt.Errorf("document conversion runtime unavailable: %w", err)
		}
	}
	if pythonRunsEnabled() {
		if err := executor.CheckPython(ctx, os.Getenv("SYNTROFIC_TEX_PYTHON_IMAGE")); err != nil {
			return fmt.Errorf("Python runtime unavailable: %w", err)
		}
	}
	compilations, err := compilejobs.New(db, projectService)
	if err != nil {
		return fmt.Errorf("configure compile worker: %w", err)
	}
	if pandocConversionsEnabled() {
		compilations.EnableDocumentConversions()
	}
	if pythonRunsEnabled() {
		compilations.EnablePython()
	}
	var selectedExecutor compilejobs.Executor = executor
	if image := os.Getenv("SYNTROFIC_TEX_POPPLER_IMAGE"); image != "" {
		withPreviews, err := executor.WithTemplatePreviews(ctx, image)
		if err != nil {
			return fmt.Errorf("template preview runtime unavailable: %w", err)
		}
		selectedExecutor = withPreviews
	}
	logger.Info("Go compile worker starting", "concurrency", concurrency)
	return compilations.RunWorker(ctx, selectedExecutor, concurrency)
}

func pandocConversionsEnabled() bool {
	return os.Getenv("SYNTROFIC_TEX_ENABLE_PANDOC") == "true"
}

func pythonRunsEnabled() bool {
	return os.Getenv("SYNTROFIC_TEX_ENABLE_PYTHON") == "true"
}
