package templates

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"regexp"

	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

var snapshotImageUUID = regexp.MustCompile(`^(?:[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}|[0-9a-f]{64})$`)

// BackfillImageRefs ensures template_image_refs rows exist for every template's
// stored snapshot image objects.
func BackfillImageRefs(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `SELECT id, source_snapshot FROM syntrofic_tex.templates`)
	if err != nil {
		return err
	}
	type ref struct {
		templateID string
		objectIDs  []string
	}
	var refs []ref
	for rows.Next() {
		var id string
		var snapshot []byte
		if err := rows.Scan(&id, &snapshot); err != nil {
			_ = rows.Close()
			return err
		}
		ids, err := extractSnapshotImageIDs(snapshot)
		if err != nil {
			_ = rows.Close()
			return fmt.Errorf("template %s: %w", id, err)
		}
		if len(ids) > 0 {
			refs = append(refs, ref{templateID: id, objectIDs: ids})
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(refs) == 0 {
		return nil
	}
	return postgres.ExecTx(ctx, db, func(tx *sql.Tx) error {
		for _, entry := range refs {
			for _, objectID := range entry.objectIDs {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO syntrofic_tex.template_image_refs(template_id, image_object_id)
					SELECT t.id, $2 FROM syntrofic_tex.templates t WHERE t.id = $1
					ON CONFLICT DO NOTHING`, entry.templateID, objectID); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func extractSnapshotImageIDs(data []byte) ([]string, error) {
	if len(data) == 0 {
		return nil, nil
	}
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	var snapshot struct {
		Files []struct {
			Image *struct {
				ObjectID string `json:"object_id"`
			} `json:"image"`
		} `json:"Files"`
	}
	if err := json.NewDecoder(io.LimitReader(reader, 64<<20)).Decode(&snapshot); err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	var ids []string
	for _, file := range snapshot.Files {
		if file.Image == nil || !snapshotImageUUID.MatchString(file.Image.ObjectID) {
			continue
		}
		if _, ok := seen[file.Image.ObjectID]; ok {
			continue
		}
		seen[file.Image.ObjectID] = struct{}{}
		ids = append(ids, file.Image.ObjectID)
	}
	return ids, nil
}
