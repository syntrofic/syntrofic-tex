package main

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func startProjectTrashMaintenance(ctx context.Context, wg *sync.WaitGroup, projectService *projects.Service) error {
	var retention time.Duration
	if value := os.Getenv("SYNTROFIC_TEX_PROJECT_RETENTION_DAYS"); value != "" {
		const day = 24 * time.Hour
		days, err := strconv.ParseInt(value, 10, 64)
		if err != nil || days < 0 || days > math.MaxInt64/int64(day) {
			return errors.New("SYNTROFIC_TEX_PROJECT_RETENTION_DAYS must be a valid nonnegative number of days")
		}
		retention = time.Duration(days) * day
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		projectService.RunTrashMaintenance(ctx, retention, slog.Default())
	}()
	return nil
}
