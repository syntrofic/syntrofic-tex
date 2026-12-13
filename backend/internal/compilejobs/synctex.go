package compilejobs

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/texprofiles"
)

const (
	// synctexSpPerBP converts TeX scaled points (sp) at 1000 magnification and unit 1
	// into PDF big points (72 dpi): (72.27 * 65536) / 72.
	synctexBPPerSP      = 72.0 / (72.27 * 65536.0)
	maxUncompressedSync = 64 << 20
	maxForwardSyncBoxes = 64
)

type syncHBox struct {
	page   int
	tag    int
	line   int
	left   float64
	top    float64
	right  float64
	bottom float64
}

type syncLeaf struct {
	page      int
	tag       int
	line      int
	x         float64
	y         float64
	hasWidth  bool
	width     float64
	height    float64
	depth     float64
	hboxIndex int
}

// EvalSyncTeX evaluates forward (source -> PDF) or reverse (PDF -> source)
// SyncTeX lookups directly in Go without launching a container.
func EvalSyncTeX(syncData []byte, query SyncQuery) (SyncPositions, error) {
	if len(syncData) == 0 || len(syncData) > maxOutputSize {
		return SyncPositions{}, errors.New("invalid SyncTeX artifact")
	}
	fromCode := query.File != ""
	if fromCode {
		if !validRelativePath(query.File) || query.Line < 0 || query.Column < 0 {
			return SyncPositions{}, errors.New("invalid source position")
		}
	} else {
		if query.Page <= 0 || math.IsNaN(query.H) || math.IsInf(query.H, 0) ||
			math.IsNaN(query.V) || math.IsInf(query.V, 0) {
			return SyncPositions{}, errors.New("invalid PDF position")
		}
	}

	var reader io.Reader = bytes.NewReader(syncData)
	if len(syncData) >= 2 && syncData[0] == 0x1f && syncData[1] == 0x8b {
		gz, err := gzip.NewReader(reader)
		if err != nil {
			return SyncPositions{}, err
		}
		defer gz.Close()
		reader = gz
	}
	limited := io.LimitReader(reader, maxUncompressedSync)
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 64<<10), 2<<20)

	mag := 1000.0
	unit := 1.0
	var xOffRaw, yOffRaw int64

	tags := make(map[int]string)
	targetPath := path.Clean(query.File)
	targetTags := make(map[int]bool)

	var hboxes []syncHBox
	var leaves []syncLeaf
	var hboxStack []int
	var currentPage int
	var lastV int64
	inContent := false
	collectPage := false

	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "Input:") {
			tagStr, rawPath, ok := strings.Cut(line[len("Input:"):], ":")
			if ok {
				if tag, err := strconv.Atoi(tagStr); err == nil {
					if rel := normalizeSyncInputPath(rawPath); rel != "" {
						tags[tag] = rel
						if fromCode && rel == targetPath {
							targetTags[tag] = true
						}
					}
				}
			}
			continue
		}
		if !inContent {
			switch {
			case line == "Content:":
				inContent = true
			case strings.HasPrefix(line, "Magnification:"):
				if v, err := strconv.ParseFloat(line[len("Magnification:"):], 64); err == nil && v > 0 {
					mag = v
				}
			case strings.HasPrefix(line, "Unit:"):
				if v, err := strconv.ParseFloat(line[len("Unit:"):], 64); err == nil && v > 0 {
					unit = v
				}
			case strings.HasPrefix(line, "X Offset:"):
				if v, err := strconv.ParseInt(line[len("X Offset:"):], 10, 64); err == nil {
					xOffRaw = v
				}
			case strings.HasPrefix(line, "Y Offset:"):
				if v, err := strconv.ParseInt(line[len("Y Offset:"):], 10, 64); err == nil {
					yOffRaw = v
				}
			}
			continue
		}

		switch line[0] {
		case '!', 'P', 'C':
			continue
		case '{':
			if p, err := strconv.Atoi(line[1:]); err == nil {
				currentPage = p
				lastV = 0
				hboxStack = hboxStack[:0]
				collectPage = fromCode || currentPage == query.Page
			}
			continue
		case '}':
			currentPage = 0
			collectPage = false
			hboxStack = hboxStack[:0]
			continue
		}
		if !collectPage || currentPage <= 0 {
			continue
		}

		unitBP := unit * (mag / 1000.0) * synctexBPPerSP
		xOffBP := float64(xOffRaw) * unitBP
		yOffBP := float64(yOffRaw) * unitBP

		switch line[0] {
		case '(':
			tag, ln, coords, ok := parseSyncTagLineCoords(line[1:])
			if !ok {
				continue
			}
			h, v, w, H, D, ok := parseSyncBoxCoords(coords, &lastV)
			if !ok {
				continue
			}
			box := makeSyncHBox(currentPage, tag, ln, h, v, w, H, D, unitBP, xOffBP, yOffBP)
			idx := len(hboxes)
			hboxes = append(hboxes, box)
			hboxStack = append(hboxStack, idx)
		case ')':
			if len(hboxStack) > 0 {
				hboxStack = hboxStack[:len(hboxStack)-1]
			}
		case 'h', 'v', 'k':
			tag, ln, coords, ok := parseSyncTagLineCoords(line[1:])
			if !ok || ln <= 0 {
				continue
			}
			pos, size, ok := strings.Cut(coords, ":")
			if !ok {
				continue
			}
			h, v, ok := parseSyncPoint(pos, &lastV)
			if !ok {
				continue
			}
			w, H, D := parseOptionalSize(size)
			enclosing := -1
			if len(hboxStack) > 0 {
				enclosing = hboxStack[len(hboxStack)-1]
			}
			leaves = append(leaves, syncLeaf{
				page: currentPage, tag: tag, line: ln,
				x: float64(h)*unitBP + xOffBP, y: float64(v)*unitBP + yOffBP,
				hasWidth: true, width: float64(w) * unitBP,
				height: float64(H) * unitBP, depth: float64(D) * unitBP,
				hboxIndex: enclosing,
			})
		case 'x', 'g', '$':
			tag, ln, coords, ok := parseSyncTagLineCoords(line[1:])
			if !ok || ln <= 0 {
				continue
			}
			h, v, ok := parseSyncPoint(coords, &lastV)
			if !ok {
				continue
			}
			enclosing := -1
			if len(hboxStack) > 0 {
				enclosing = hboxStack[len(hboxStack)-1]
			}
			leaves = append(leaves, syncLeaf{
				page: currentPage, tag: tag, line: ln,
				x: float64(h)*unitBP + xOffBP, y: float64(v)*unitBP + yOffBP,
				hboxIndex: enclosing,
			})
		case '[':
			// Update lastV shorthand if needed.
			_, _, coords, ok := parseSyncTagLineCoords(line[1:])
			if ok {
				_, _, _, _, _, _ = parseSyncBoxCoords(coords, &lastV)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return SyncPositions{}, err
	}

	if fromCode {
		return resolveForwardSync(query.Line, targetTags, hboxes, leaves), nil
	}
	return resolveReverseSync(query.H, query.V, tags, hboxes, leaves), nil
}

func resolveForwardSync(targetLine int, targetTags map[int]bool, hboxes []syncHBox, leaves []syncLeaf) SyncPositions {
	if len(targetTags) == 0 {
		return SyncPositions{}
	}
	type rectKey struct {
		page       int
		h, v, w, H int64
	}
	bestDiff := math.MaxInt
	var rects []PDFPosition
	seen := make(map[rectKey]bool)

	addBox := func(line int, box syncHBox) {
		if box.page <= 0 || (box.right <= box.left && box.bottom <= box.top) {
			return
		}
		diff := line - targetLine
		if diff < 0 {
			diff = -diff
		}
		if diff > bestDiff {
			return
		}
		if diff < bestDiff {
			bestDiff = diff
			rects = rects[:0]
			clear(seen)
		}
		w := max(0, box.right-box.left)
		H := max(0, box.bottom-box.top)
		key := rectKey{
			page: box.page,
			h:    int64(math.Round(box.left * 100)),
			v:    int64(math.Round(box.bottom * 100)),
			w:    int64(math.Round(w * 100)),
			H:    int64(math.Round(H * 100)),
		}
		if seen[key] || len(rects) >= maxForwardSyncBoxes {
			return
		}
		seen[key] = true
		rects = append(rects, PDFPosition{
			Page:   box.page,
			H:      box.left,
			V:      box.bottom,
			Width:  w,
			Height: H,
		})
	}

	for _, leaf := range leaves {
		if !targetTags[leaf.tag] || leaf.line <= 0 {
			continue
		}
		if leaf.hboxIndex >= 0 {
			addBox(leaf.line, hboxes[leaf.hboxIndex])
			continue
		}
		if leaf.width != 0 || leaf.height+leaf.depth != 0 {
			left := leaf.x
			right := leaf.x + leaf.width
			if right < left {
				left, right = right, left
			}
			addBox(leaf.line, syncHBox{
				page: leaf.page, left: left, right: right,
				top: leaf.y - leaf.height, bottom: leaf.y + leaf.depth,
			})
		}
	}
	for _, box := range hboxes {
		if !targetTags[box.tag] || box.line <= 0 {
			continue
		}
		addBox(box.line, box)
	}
	return SyncPositions{PDF: rects}
}

func resolveReverseSync(targetH, targetV float64, tags map[int]string, hboxes []syncHBox, leaves []syncLeaf) SyncPositions {
	bestDist := math.Inf(1)
	bestTie := math.Inf(1)
	var bestFile string
	var bestLine int

	consider := func(file string, line int, dist, tie float64) {
		if file == "" || line <= 0 {
			return
		}
		if dist < bestDist-1e-6 || (math.Abs(dist-bestDist) <= 1e-6 && tie < bestTie) {
			bestDist = dist
			bestTie = tie
			bestFile = file
			bestLine = line
		}
	}

	for _, leaf := range leaves {
		file := tags[leaf.tag]
		if file == "" || leaf.line <= 0 {
			continue
		}
		var dx, dy float64
		if leaf.hboxIndex >= 0 {
			box := hboxes[leaf.hboxIndex]
			dy = intervalDist(targetV, box.top-1.5, box.bottom+1.5)
		} else {
			dy = math.Abs(targetV - leaf.y)
		}
		if leaf.hasWidth && leaf.width > 0 {
			dx = intervalDist(targetH, leaf.x, leaf.x+leaf.width)
		} else {
			dx = math.Abs(targetH - leaf.x)
		}
		dist := dy*16 + dx
		consider(file, leaf.line, dist, math.Hypot(dx, dy))
	}

	for _, box := range hboxes {
		file := tags[box.tag]
		if file == "" || box.line <= 0 {
			continue
		}
		dy := intervalDist(targetV, box.top-1.5, box.bottom+1.5)
		dx := intervalDist(targetH, box.left, box.right)
		// Slight penalty ensures child leaves inside an \input wrapper win ties.
		dist := dy*16 + dx + 0.5
		consider(file, box.line, dist, math.Hypot(dx, dy)+0.5)
	}

	if bestFile == "" {
		return SyncPositions{}
	}
	return SyncPositions{Code: []CodePosition{{File: bestFile, Line: bestLine, Column: -1}}}
}

func intervalDist(value, low, high float64) float64 {
	if value < low {
		return low - value
	}
	if value > high {
		return value - high
	}
	return 0
}

func makeSyncHBox(page, tag, line int, h, v, w, H, D int64, unitBP, xOffBP, yOffBP float64) syncHBox {
	left := float64(h)*unitBP + xOffBP
	width := float64(w) * unitBP
	if width < 0 {
		left += width
		width = -width
	}
	bottom := float64(v+D)*unitBP + yOffBP
	height := float64(H+D) * unitBP
	if height < 0 {
		height = -height
	}
	return syncHBox{
		page: page, tag: tag, line: line,
		left: left, right: left + width,
		top: bottom - height, bottom: bottom,
	}
}

func normalizeSyncInputPath(raw string) string {
	raw = strings.TrimSpace(raw)
	for _, prefix := range []string{"/work/project/", "/work/p/", "/input/"} {
		if cut, ok := strings.CutPrefix(raw, prefix); ok {
			raw = strings.TrimPrefix(cut, "./")
			clean := path.Clean(raw)
			if validRelativePath(clean) {
				return clean
			}
			return ""
		}
	}
	if strings.HasPrefix(raw, "/") {
		return ""
	}
	clean := path.Clean(strings.TrimPrefix(raw, "./"))
	if validRelativePath(clean) {
		return clean
	}
	return ""
}

func parseSyncTagLineCoords(rest string) (tag, line int, coords string, ok bool) {
	prefix, coords, ok := strings.Cut(rest, ":")
	if !ok {
		return 0, 0, "", false
	}
	tagStr, lineStr, ok := strings.Cut(prefix, ",")
	if !ok {
		return 0, 0, "", false
	}
	tag, err1 := strconv.Atoi(tagStr)
	line, err2 := strconv.Atoi(lineStr)
	if err1 != nil || err2 != nil {
		return 0, 0, "", false
	}
	return tag, line, coords, true
}

func parseSyncBoxCoords(rest string, lastV *int64) (h, v, w, H, D int64, ok bool) {
	pos, size, ok := strings.Cut(rest, ":")
	if !ok {
		return 0, 0, 0, 0, 0, false
	}
	h, v, ok = parseSyncPoint(pos, lastV)
	if !ok {
		return 0, 0, 0, 0, 0, false
	}
	p1, r1, ok1 := strings.Cut(size, ",")
	if !ok1 {
		return 0, 0, 0, 0, 0, false
	}
	p2, p3, ok2 := strings.Cut(r1, ",")
	if !ok2 {
		return 0, 0, 0, 0, 0, false
	}
	var err error
	if w, err = strconv.ParseInt(p1, 10, 64); err != nil {
		return 0, 0, 0, 0, 0, false
	}
	if H, err = strconv.ParseInt(p2, 10, 64); err != nil {
		return 0, 0, 0, 0, 0, false
	}
	if D, err = strconv.ParseInt(p3, 10, 64); err != nil {
		return 0, 0, 0, 0, 0, false
	}
	return h, v, w, H, D, true
}

func parseSyncPoint(pos string, lastV *int64) (h, v int64, ok bool) {
	hs, vs, ok := strings.Cut(pos, ",")
	if !ok {
		return 0, 0, false
	}
	var err error
	if h, err = strconv.ParseInt(hs, 10, 64); err != nil {
		return 0, 0, false
	}
	if vs == "=" {
		return h, *lastV, true
	}
	if v, err = strconv.ParseInt(vs, 10, 64); err != nil {
		return 0, 0, false
	}
	*lastV = v
	return h, v, true
}

func parseOptionalSize(size string) (w, H, D int64) {
	parts := strings.Split(size, ",")
	if len(parts) >= 1 {
		w, _ = strconv.ParseInt(parts[0], 10, 64)
	}
	if len(parts) >= 2 {
		H, _ = strconv.ParseInt(parts[1], 10, 64)
	}
	if len(parts) >= 3 {
		D, _ = strconv.ParseInt(parts[2], 10, 64)
	}
	return w, H, D
}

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
	active, err := projects.IsActiveMember(ctx, s.db, projectID, userID)
	if err != nil {
		return syncResult{}, errors.New("cannot load SyncTeX input")
	}
	if !active {
		return syncResult{}, nil
	}
	var hasDocPaths bool
	var docPathsJSON, legacyInput, syncInline []byte
	var syncSHA string
	err = s.db.QueryRowContext(ctx, `
		SELECT b.doc_paths IS NOT NULL,
		       to_jsonb(coalesce(b.doc_paths, ARRAY[]::text[])),
		       CASE WHEN b.doc_paths IS NULL THEN b.input ELSE NULL END,
		       a.sha256, a.content`+readableArtifacts+`
		AND a.name = 'output.synctex.gz'`, buildID, projectID).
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
