package projects

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"regexp"
	"strings"
	"sync"
)

//go:embed templates/package-metadata.json.gz
var compressedPackageMetadata []byte

var metadataCatalog = sync.OnceValues(func() (map[string]json.RawMessage, error) {
	reader, err := gzip.NewReader(bytes.NewReader(compressedPackageMetadata))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	var catalog map[string]json.RawMessage
	err = json.NewDecoder(reader).Decode(&catalog)
	return catalog, err
})

var (
	labelPattern         = regexp.MustCompile(`\\label\{(.{0,80}?)\}`)
	labelOptionPattern   = regexp.MustCompile(`\blabel=\{?(.{0,80}?)[\s},\]]`)
	packagePattern       = regexp.MustCompile(`^\\(?:usepackage|RequirePackage)(?:\[.{0,80}?\])?\{(.{0,80}?)\}`)
	documentClassPattern = regexp.MustCompile(`^\\documentclass(?:\[.{0,80}?\])?\{(.{0,80}?)\}`)
)

type documentMetadata struct {
	Labels        []string                   `json:"labels"`
	Packages      map[string]json.RawMessage `json:"packages"`
	PackageNames  []string                   `json:"packageNames"`
	DocumentClass *string                    `json:"documentClass"`
}

func extractMetadata(content string, catalog map[string]json.RawMessage) documentMetadata {
	metadata := documentMetadata{Labels: []string{}, Packages: map[string]json.RawMessage{}, PackageNames: []string{}}
	for line := range strings.SplitSeq(content, "\n") {
		for i := range len(line) {
			if line[i] == '%' && (i == 0 || line[i-1] != '\\') {
				line = line[:i]
				break
			}
		}
		for _, pattern := range []*regexp.Regexp{labelPattern, labelOptionPattern} {
			for _, match := range pattern.FindAllStringSubmatch(line, -1) {
				if label := strings.TrimSpace(match[1]); label != "" {
					metadata.Labels = append(metadata.Labels, label)
				}
			}
		}
		if match := packagePattern.FindStringSubmatch(line); match != nil {
			for value := range strings.SplitSeq(match[1], ",") {
				if name := strings.TrimSpace(value); name != "" {
					metadata.PackageNames = append(metadata.PackageNames, name)
					if commands, ok := catalog[name]; ok {
						metadata.Packages[name] = commands
					}
				}
			}
		}
		if metadata.DocumentClass == nil {
			if match := documentClassPattern.FindStringSubmatch(line); match != nil {
				metadata.DocumentClass = &match[1]
			}
		}
	}
	return metadata
}

func (s *Service) metadata(ctx context.Context, userID, projectID string) (map[string]documentMetadata, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := readRecord(ctx, tx, userID, projectID); err != nil {
		return nil, err
	}
	catalog, err := metadataCatalog()
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, body FROM syntrofic_tex.project_entries WHERE project_id = $1 AND kind = 'doc'`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string]documentMetadata{}
	for rows.Next() {
		var id, body string
		if err := rows.Scan(&id, &body); err != nil {
			return nil, err
		}
		result[id] = extractMetadata(body, catalog)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, tx.Commit()
}
