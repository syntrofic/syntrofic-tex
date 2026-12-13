package compilejobs

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

const readableArtifacts = `
	FROM syntrofic_tex.compile_artifacts a
	JOIN syntrofic_tex.compile_builds b ON b.id = a.build_id
	JOIN syntrofic_tex.project_members m ON m.project_id = b.project_id AND m.user_id = $3
	    AND syntrofic_tex.project_membership_active(m.project_id,m.user_id)
	WHERE b.id = $1 AND b.project_id = $2`

type outputFile struct {
	Path      string      `json:"path"`
	URL       string      `json:"url"`
	Type      string      `json:"type"`
	Build     string      `json:"build"`
	Size      int64       `json:"size,omitempty"`
	ContentID string      `json:"contentId,omitempty"`
	Ranges    *[]struct{} `json:"ranges,omitempty"`
	CreatedAt *time.Time  `json:"createdAt,omitempty"`
}

func (s *Service) writeResult(w http.ResponseWriter, r *http.Request, userID, projectID string, current build) {
	value := response{Status: current.Status, BuildID: current.ID}
	if current.StartedAt.Valid && current.FinishedAt.Valid {
		value.Timings = map[string]int64{"compileE2E": current.FinishedAt.Time.Sub(current.StartedAt.Time).Milliseconds()}
	}
	if current.active() {
		writeJSON(w, value)
		return
	}
	rows, err := s.db.QueryContext(r.Context(), `SELECT a.name, coalesce(a.byte_size, octet_length(a.content), 0), a.sha256`+readableArtifacts+` ORDER BY a.name`, current.ID, projectID, userID)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var file outputFile
		var hash string
		if err := rows.Scan(&file.Path, &file.Size, &hash); err != nil {
			writeHTTPError(w, err)
			return
		}
		file.Build = current.ID
		file.Type = strings.TrimPrefix(path.Ext(file.Path), ".")
		file.URL = outputURL(projectID, current.ID, file.Path)
		if file.Path == "output.pdf" {
			file.ContentID = hash
			file.Ranges = &[]struct{}{}
			if current.FinishedAt.Valid {
				file.CreatedAt = &current.FinishedAt.Time
			}
		}
		value.OutputFiles = append(value.OutputFiles, file)
	}
	if err := rows.Err(); err != nil {
		writeHTTPError(w, err)
		return
	}
	if len(value.OutputFiles) != 0 {
		value.OutputFilesArchive = &outputFile{Path: "output.zip", Type: "zip", Build: current.ID, URL: outputURL(projectID, current.ID, "output.zip")}
	}
	writeJSON(w, value)
}

func outputURL(projectID, buildID, name string) string {
	return "/project/" + url.PathEscape(projectID) + "/build/" + url.PathEscape(buildID) + "/output/" + url.PathEscape(name)
}

func (s *Service) artifactHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	s.serveArtifact(w, r, userID, r.PathValue("filename"), false)
}

func (s *Service) downloadPDF(w http.ResponseWriter, r *http.Request, userID string) {
	s.serveArtifact(w, r, userID, "output.pdf", true)
}

func (s *Service) serveArtifact(w http.ResponseWriter, r *http.Request, userID, filename string, attachment bool) {
	if !validRelativePath(filename) || strings.Contains(filename, "/") {
		http.NotFound(w, r)
		return
	}
	projectID, buildID := r.PathValue("projectID"), r.PathValue("buildID")
	current, err := s.get(r.Context(), userID, projectID, buildID)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	if current.active() || (r.PathValue("compileUserID") != "" && r.PathValue("compileUserID") != current.UserID) {
		http.NotFound(w, r)
		return
	}
	if filename == "output.zip" {
		s.serveArchive(w, r, userID, projectID, buildID)
		return
	}
	var hash string
	var size int64
	var hasInline bool
	var magic []byte
	err = s.db.QueryRowContext(r.Context(), `
		SELECT a.sha256, coalesce(a.byte_size, octet_length(a.content), 0), a.content IS NOT NULL,
		       CASE WHEN a.content IS NOT NULL AND right(a.name, 4) = '.pdf' THEN substring(a.content FROM 1 FOR 5) ELSE NULL END`+
		readableArtifacts+` AND a.name = $4`, buildID, projectID, userID, filename).Scan(&hash, &size, &hasInline, &magic)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	etag := `"` + hash + `"`
	w.Header().Set("ETag", etag)
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) && ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	contentType := artifactContentType(filename, magic)
	if !hasInline {
		if rc, _, ok, openErr := s.openArtifactReadSeeker(r.Context(), hash, false); openErr == nil && ok {
			defer rc.Close()
			if path.Ext(filename) == ".pdf" {
				var head [5]byte
				if n, _ := io.ReadFull(rc, head[:]); n > 0 {
					contentType = artifactContentType(filename, head[:n])
				}
				if _, seekErr := rc.Seek(0, io.SeekStart); seekErr != nil {
					writeHTTPError(w, seekErr)
					return
				}
			}
			setDownloadHeaders(w, filename, contentType, attachment || contentType == "application/octet-stream")
			if r.Method == http.MethodHead && r.Header.Get("Range") == "" {
				if !current.FinishedAt.Time.IsZero() {
					w.Header().Set("Last-Modified", current.FinishedAt.Time.UTC().Format(http.TimeFormat))
				}
				w.Header().Set("Accept-Ranges", "bytes")
				w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
				w.WriteHeader(http.StatusOK)
				return
			}
			http.ServeContent(w, r, filename, current.FinishedAt.Time, rc)
			return
		}
	}
	var inline []byte
	if hasInline {
		err = s.db.QueryRowContext(r.Context(), `SELECT a.content`+readableArtifacts+` AND a.name = $4`, buildID, projectID, userID, filename).Scan(&inline)
		if err != nil {
			writeHTTPError(w, err)
			return
		}
	}
	artifact, err := s.readArtifactBytes(r.Context(), hash, inline)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	contentType = artifactContentType(filename, artifact)
	setDownloadHeaders(w, filename, contentType, attachment || contentType == "application/octet-stream")
	if r.Method == http.MethodHead && r.Header.Get("Range") == "" {
		if !current.FinishedAt.Time.IsZero() {
			w.Header().Set("Last-Modified", current.FinishedAt.Time.UTC().Format(http.TimeFormat))
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.FormatInt(int64(len(artifact)), 10))
		w.WriteHeader(http.StatusOK)
		return
	}
	http.ServeContent(w, r, filename, current.FinishedAt.Time, bytes.NewReader(artifact))
}

func artifactContentType(filename string, contentPrefix []byte) string {
	switch path.Ext(filename) {
	case ".pdf":
		if len(contentPrefix) >= 5 && bytes.Equal(contentPrefix[:5], []byte("%PDF-")) {
			return "application/pdf"
		}
	case ".log", ".blg", ".bbl", ".aux", ".toc", ".idx", ".ind", ".ilg", ".gls", ".glo", ".glg", ".bcf", ".xml", ".acn", ".acr", ".alg", ".fls", ".lof", ".lot", ".out":
		return "text/plain; charset=utf-8"
	case ".gz":
		return "application/gzip"
	}
	return "application/octet-stream"
}

func ifNoneMatchMatches(header, targetETag string) bool {
	if header == "" {
		return false
	}
	for {
		header = strings.TrimLeft(header, " \t,")
		if header == "" {
			return false
		}
		if header[0] == '*' {
			return true
		}
		if strings.HasPrefix(header, "W/") {
			header = header[2:]
		}
		if len(header) == 0 || header[0] != '"' {
			return false
		}
		end := strings.IndexByte(header[1:], '"')
		if end < 0 {
			return false
		}
		if header[:end+2] == targetETag {
			return true
		}
		header = header[end+2:]
	}
}

type archiveItem struct {
	name   string
	sha256 string
	inline []byte
}

func (s *Service) serveArchive(w http.ResponseWriter, r *http.Request, userID, projectID, buildID string) {
	rows, err := s.db.QueryContext(r.Context(), `SELECT a.name, a.sha256, a.content`+readableArtifacts+` ORDER BY a.name`, buildID, projectID, userID)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	defer rows.Close()
	var items []archiveItem
	for rows.Next() {
		var item archiveItem
		if err := rows.Scan(&item.name, &item.sha256, &item.inline); err != nil {
			writeHTTPError(w, err)
			return
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		writeHTTPError(w, err)
		return
	}
	_ = rows.Close()

	bundle, err := s.archiveEntries(r.Context(), items)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	setDownloadHeaders(w, "output.zip", "application/zip", true)
	http.ServeContent(w, r, "output.zip", time.Time{}, bytes.NewReader(bundle))
}

func (s *Service) archiveEntries(ctx context.Context, items []archiveItem) ([]byte, error) {
	if len(items) == 0 {
		return nil, sql.ErrNoRows
	}
	var archive bytes.Buffer
	w := zip.NewWriter(&archive)
	for _, item := range items {
		if !validRelativePath(item.name) || strings.Contains(item.name, "/") || item.name == "output.zip" {
			return nil, errInvalidInput
		}
		data, err := s.readArtifactBytes(ctx, item.sha256, item.inline)
		if err != nil {
			return nil, err
		}
		entry, err := w.CreateHeader(&zip.FileHeader{Name: item.name, Method: zip.Store})
		if err != nil {
			return nil, err
		}
		if _, err := entry.Write(data); err != nil {
			return nil, err
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return archive.Bytes(), nil
}

func setDownloadHeaders(w http.ResponseWriter, filename, contentType string, attachment bool) {
	disposition := "inline"
	if attachment {
		disposition = "attachment"
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": filename}))
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
}
