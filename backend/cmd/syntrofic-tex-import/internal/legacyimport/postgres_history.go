package legacyimport

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"strconv"

	"go.mongodb.org/mongo-driver/v2/bson"
)

var errHistorySourceRequired = errors.New("set SYNTROFIC_TEX_SOURCE_HISTORY_POSTGRES_URL for numeric upstream history IDs")

type historyChunkMetadata struct {
	ID         string
	Start, End int64
}

// ConfigurePostgresHistory supplies the independent, read-only project-history
// database for projects whose BSON history ID is an integer. Legacy authors
// can be attributed through an explicit alias map of numeric IDs.
func (i *Importer) ConfigurePostgresHistory(source *sql.DB, authors map[string]string) error {
	if source == nil {
		return errors.New("the PostgreSQL history source is missing")
	}
	for from, to := range authors {
		if _, ok := parseLegacyHistoryID(from); !ok || !validID(to) {
			return errors.New("legacy history author mapping needs positive numeric source IDs and 24-character target IDs")
		}
	}
	i.historyDB = source
	i.historyAuthors = maps.Clone(authors)
	return nil
}

func parseLegacyHistoryID(id string) (int32, bool) {
	value, err := strconv.ParseInt(id, 10, 32)
	return int32(value), err == nil && value > 0 && strconv.FormatInt(value, 10) == id
}

func readHistoryID(id bson.RawValue) (string, error) {
	switch id.Type {
	case 0, bson.TypeNull:
		return "", nil
	case bson.TypeString:
		if value, ok := id.StringValueOK(); ok && (value == "" || validHistoryID(value)) {
			return value, nil
		}
	case bson.TypeInt32, bson.TypeInt64, bson.TypeDouble:
		if value, ok := id.AsInt64OK(); ok {
			if real, isDouble := id.DoubleOK(); isDouble && real != float64(value) {
				break
			}
			numeric := strconv.FormatInt(value, 10)
			if _, ok := parseLegacyHistoryID(numeric); ok {
				return numeric, nil
			}
		}
	}
	return "", errors.New("invalid upstream history project ID")
}

func (i *Importer) postgresHistory(ctx context.Context, id int32) ([]historyChunkMetadata, map[string]blobMetadata, error) {
	if i.historyDB == nil {
		return nil, nil, errHistorySourceRequired
	}

	tx, err := i.historyDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, nil, errors.New("open read-only source PostgreSQL history snapshot")
	}
	defer tx.Rollback()
	chunks, err := readPostgresChunks(ctx, tx, id)
	if err != nil {
		return nil, nil, err
	}
	blobs, err := readPostgresBlobMetadata(ctx, tx, id)
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, errors.New("close source PostgreSQL history snapshot")
	}
	return chunks, blobs, nil
}

func readPostgresChunks(ctx context.Context, tx *sql.Tx, id int32) ([]historyChunkMetadata, error) {
	// Pending chunks have no confirmed object and old_chunks contains replaced
	// copies. Upstream reads only its active and closed records from chunks.
	rows, err := tx.QueryContext(ctx, `
		SELECT id,start_version,end_version FROM public.chunks
		 WHERE doc_id=$1 ORDER BY start_version,end_version,id`, id)
	if err != nil {
		return nil, fmt.Errorf("read source PostgreSQL history chunks for %d", id)
	}
	defer rows.Close()
	var chunks []historyChunkMetadata
	for rows.Next() {
		var key int32
		var chunk historyChunkMetadata
		if err := rows.Scan(&key, &chunk.Start, &chunk.End); err != nil || key <= 0 {
			return nil, fmt.Errorf("invalid source PostgreSQL history chunk metadata for %d", id)
		}
		chunk.ID = strconv.FormatInt(int64(key), 10)
		chunks = append(chunks, chunk)
	}
	if rows.Err() != nil {
		return nil, fmt.Errorf("read source PostgreSQL history chunks for %d", id)
	}
	if len(chunks) == 0 {
		return nil, fmt.Errorf("no confirmed source PostgreSQL history chunks for %d", id)
	}
	return chunks, nil
}

func readPostgresBlobMetadata(ctx context.Context, tx *sql.Tx, id int32) (map[string]blobMetadata, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT encode(hash_bytes,'hex'),byte_length,string_length FROM public.project_blobs WHERE project_id=$1`, id)
	if err != nil {
		return nil, fmt.Errorf("read source PostgreSQL project blobs for %d", id)
	}
	defer rows.Close()
	blobs := map[string]blobMetadata{}
	for rows.Next() {
		var hash string
		var metadata blobMetadata
		if err := rows.Scan(&hash, &metadata.Bytes, &metadata.Units); err != nil ||
			!gitHash.MatchString(hash) || metadata.Bytes < 0 || metadata.Units != nil && *metadata.Units < 0 {
			return nil, fmt.Errorf("invalid source PostgreSQL blob metadata for %d", id)
		}
		blobs[hash] = metadata
	}
	if rows.Err() != nil {
		return nil, fmt.Errorf("read source PostgreSQL project blobs for %d", id)
	}
	return blobs, nil
}
