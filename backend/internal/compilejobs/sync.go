package compilejobs

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/texprofiles"
)

type SyncQuery struct {
	File      string `json:"file,omitempty"`
	Line      int    `json:"line,omitempty"`
	Column    int    `json:"column,omitempty"`
	Page      int    `json:"page,omitempty"`
	H         float64
	V         float64
	Execution texprofiles.Execution `json:"-"`
}

type PDFPosition struct {
	Page   int     `json:"page"`
	H      float64 `json:"h"`
	V      float64 `json:"v"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

type CodePosition struct {
	File   string `json:"file"`
	Line   int    `json:"line"`
	Column int    `json:"column"`
}

type SyncPositions struct {
	PDF  []PDFPosition
	Code []CodePosition
}

type syncResult struct {
	Available bool
	Positions SyncPositions
}

func (s *Service) evalSyncDirect(ctx context.Context, userID, projectID, buildID string, query SyncQuery) (syncResult, error) {
	var hasDocPaths bool
	var docPathsJSON, legacyInput, syncInline []byte
	var syncSHA string
	err := s.db.QueryRowContext(ctx, `
		SELECT b.doc_paths IS NOT NULL,
		       to_jsonb(coalesce(b.doc_paths, ARRAY[]::text[])),
		       CASE WHEN b.doc_paths IS NULL THEN b.input ELSE NULL END,
		       a.sha256, a.content`+readableArtifacts+`
		AND a.name = 'output.synctex.gz'`, buildID, projectID, userID).
		Scan(&hasDocPaths, &docPathsJSON, &legacyInput, &syncSHA, &syncInline)
	if errors.Is(err, sql.ErrNoRows) {
		return syncResult{}, nil
	}
	if err != nil {
		return syncResult{}, errors.New("cannot load SyncTeX input")
	}
	documents := make(map[string]bool)
	if hasDocPaths {
		var paths []string
		if err := json.Unmarshal(docPathsJSON, &paths); err != nil {
			return syncResult{}, errors.New("invalid SyncTeX document index")
		}
		for _, p := range paths {
			documents[p] = true
		}
	} else {
		var captured struct {
			Snapshot struct {
				Files []struct {
					Kind string
					Path string
				}
			}
		}
		if err := json.Unmarshal(legacyInput, &captured); err != nil {
			return syncResult{}, errors.New("invalid SyncTeX snapshot")
		}
		for _, file := range captured.Snapshot.Files {
			if file.Kind == "doc" {
				documents[file.Path] = true
			}
		}
	}
	if query.File != "" && !documents[query.File] {
		return syncResult{}, nil
	}
	syncMap, err := s.readArtifactBytes(ctx, syncSHA, syncInline)
	if err != nil {
		return syncResult{}, errors.New("cannot load SyncTeX map")
	}
	positions, err := EvalSyncTeX(syncMap, query)
	if err != nil {
		return syncResult{}, errors.New("SyncTeX execution failed")
	}
	code := make([]CodePosition, 0, len(positions.Code))
	for _, item := range positions.Code {
		if documents[item.File] {
			code = append(code, item)
		}
	}
	positions.Code = code
	return syncResult{Available: true, Positions: positions}, nil
}

func (s *Service) syncHTTP(fromCode bool) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, r *http.Request, userID string) {
		params := r.URL.Query()
		buildID, projectID := params.Get("buildId"), r.PathValue("projectID")
		query, valid := parseSyncParams(params, fromCode)
		if _, err := hex.DecodeString(buildID); !valid || len(buildID) != 24 || err != nil {
			http.Error(w, "Invalid SyncTeX query", http.StatusBadRequest)
			return
		}
		if _, err := s.get(r.Context(), userID, projectID, buildID); err != nil {
			writeHTTPError(w, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		result, err := s.evalSyncDirect(ctx, userID, projectID, buildID, query)
		if err != nil {
			writeHTTPError(w, err)
			return
		}
		if !result.Available {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		reply := map[string]any{"downloadedFromCache": false}
		if fromCode {
			reply["pdf"] = append([]PDFPosition{}, result.Positions.PDF...)
		} else {
			reply["code"] = append([]CodePosition{}, result.Positions.Code...)
		}
		_ = json.NewEncoder(w).Encode(reply)
	}
}

func parseSyncParams(params url.Values, fromCode bool) (SyncQuery, bool) {
	if fromCode {
		file := params.Get("file")
		// The browser adds /./ before a main file in a subfolder.
		// Reject other non-canonical components before normalizing it.
		file = strings.ReplaceAll(file, "/./", "/")
		line, lineErr := strconv.ParseUint(params.Get("line"), 10, 31)
		column, columnErr := strconv.ParseUint(params.Get("column"), 10, 31)
		return SyncQuery{File: file, Line: int(line), Column: int(column)},
			validRelativePath(file) && file == path.Clean(file) && lineErr == nil && columnErr == nil
	}
	page, pageErr := strconv.ParseUint(params.Get("page"), 10, 31)
	h, hOK := parseCoordinate(params.Get("h"))
	v, vOK := parseCoordinate(params.Get("v"))
	return SyncQuery{Page: int(page), H: h, V: v}, page > 0 && pageErr == nil && hOK && vOK
}

func parseCoordinate(value string) (float64, bool) {
	if len(value) > 48 || strings.ContainsAny(value, "eExXpP") {
		return 0, false
	}
	number, err := strconv.ParseFloat(value, 64)
	return number, err == nil && !math.IsNaN(number) && !math.IsInf(number, 0)
}
