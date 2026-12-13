package projects

import (
	"archive/zip"
	"context"
	"database/sql"
	"fmt"
	"github.com/syntrofic/syntrofic-tex/backend/internal/objectid"
	"io"
	"mime"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode"
)

const (
	maxBatchZIPProjects          = 50
	maxBatchZIPUncompressedBytes = 1 << 30
)

func (s *Service) downloadProjectsZIP(w http.ResponseWriter, r *http.Request, userID string) error {
	rawIDs := strings.Split(r.URL.Query().Get("project_ids"), ",")
	seen := make(map[string]bool, len(rawIDs))
	ids := make([]string, 0, len(rawIDs))
	for _, projectID := range rawIDs {
		if !objectid.Valid(projectID) {
			return ErrInvalid
		}
		if !seen[projectID] {
			seen[projectID] = true
			ids = append(ids, projectID)
		}
	}
	if len(ids) == 0 || len(ids) > maxBatchZIPProjects {
		return ErrLimit
	}

	// Resolve the entire batch before preparing any files. A single missing or
	// inaccessible project must not disclose an authorized subset.
	ctx := r.Context()
	if err := s.authorizeDownloadBatch(ctx, userID, ids); err != nil {
		return err
	}
	archive, err := os.CreateTemp("", "syntrofic-projects-*.zip")
	if err != nil {
		return err
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	writer := zip.NewWriter(archive)
	names := map[string]bool{}
	var cumulativeBytes int64
	for _, projectID := range ids {
		snapshot, err := s.Snapshot(ctx, userID, projectID)
		if err != nil {
			return err
		}
		for _, file := range snapshot.Files {
			cumulativeBytes += int64(file.Size())
			if cumulativeBytes > maxBatchZIPUncompressedBytes {
				return ErrLimit
			}
		}
		entry, err := writer.CreateHeader(&zip.FileHeader{
			Name: batchZIPFilename(snapshot.Name, names), Method: zip.Store,
		})
		if err != nil {
			return err
		}
		if err := s.writeProjectZIP(ctx, entry, snapshot); err != nil {
			return err
		}
	}
	if err := writer.Close(); err != nil {
		return err
	}
	filename := fmt.Sprintf("Overleaf Projects (%d items).zip", len(ids))
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Accel-Buffering", "no")
	http.ServeContent(w, r, filename, time.Time{}, archive)
	return nil
}

func (s *Service) authorizeDownloadBatch(ctx context.Context, userID string, ids []string) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range ids {
		if _, err := readRecord(ctx, tx, userID, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Service) writeProjectZIP(ctx context.Context, destination io.Writer, snapshot Snapshot) error {
	// The project download records file paths. Empty folders have no archive
	// entries, the same as in the upstream single-project download.
	snapshot.Folders = nil
	return s.WriteSnapshotZIP(ctx, destination, snapshot)
}

func batchZIPFilename(project string, seen map[string]bool) string {
	base := strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || unicode.IsControl(r) {
			return '_'
		}
		return r
	}, project))
	if base == "" || base == "." || base == ".." {
		base = "Project"
	}
	name := base + ".zip"
	for suffix := 2; seen[strings.ToLower(name)]; suffix++ {
		name = fmt.Sprintf("%s (%d).zip", base, suffix)
	}
	seen[strings.ToLower(name)] = true
	return name
}
