package projects

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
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

type docMetadataResponse struct {
	DocID string           `json:"docId"`
	Meta  documentMetadata `json:"meta"`
}

func (s *Service) refreshDocumentMetadata(w http.ResponseWriter, r *http.Request, userID string) error {
	var input struct {
		Broadcast *bool `json:"broadcast"`
	}
	if err := readOptionalJSON(w, r, &input); err != nil {
		return err
	}
	projectID, docID := r.PathValue("projectID"), r.PathValue("entityID")
	broadcast := input.Broadcast == nil || *input.Broadcast
	if broadcast {
		role, _, err := s.ProjectRole(r.Context(), userID, projectID)
		if err != nil {
			return err
		}
		if role != "owner" && role != "readAndWrite" && role != "review" {
			return ErrForbidden
		}
		defer s.lockTree(projectID)()
	}
	meta, err := s.documentMetadata(r.Context(), userID, projectID, docID)
	if err != nil {
		return err
	}
	result := docMetadataResponse{DocID: docID, Meta: meta}
	if !broadcast {
		return writeJSON(w, result)
	}
	s.publishTree(r.Context(), projectID, "broadcastDocMeta", result)
	w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Service) documentMetadata(ctx context.Context, userID, projectID, docID string) (documentMetadata, error) {
	var body string
	err := s.db.QueryRowContext(ctx, `
		SELECT e.body FROM syntrofic_tex.project_entries e
		  JOIN syntrofic_tex.project_members m ON m.project_id = e.project_id
		 WHERE e.project_id = $1 AND e.id = $2 AND e.kind = 'doc' AND m.user_id = $3
		   AND syntrofic_tex.project_membership_active(m.project_id,m.user_id)`,
		projectID, docID, userID).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return documentMetadata{}, ErrNotFound
	}
	if err != nil {
		return documentMetadata{}, err
	}
	catalog, err := metadataCatalog()
	if err != nil {
		return documentMetadata{}, err
	}
	return extractMetadata(body, catalog), nil
}
