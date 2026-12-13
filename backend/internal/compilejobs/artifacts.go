package compilejobs

import (
	"archive/zip"
	"bytes"
	"database/sql"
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
	rows, err := s.db.QueryContext(r.Context(), `SELECT a.name, octet_length(a.content), a.sha256`+readableArtifacts+` ORDER BY a.name`, current.ID, projectID, userID)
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
	var magic []byte
	err = s.db.QueryRowContext(r.Context(), `
		SELECT a.sha256, octet_length(a.content), CASE WHEN right(a.name, 4) = '.pdf' THEN substring(a.content FROM 1 FOR 5) ELSE NULL END`+
		readableArtifacts+` AND a.name = $4`, buildID, projectID, userID, filename).Scan(&hash, &size, &magic)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	contentType := "application/octet-stream"
	switch path.Ext(filename) {
	case ".pdf":
		if bytes.Equal(magic, []byte("%PDF-")) {
			contentType = "application/pdf"
		}
	case ".log", ".blg", ".bbl", ".aux", ".toc", ".idx", ".ind", ".ilg", ".gls", ".glo", ".glg", ".bcf", ".xml", ".acn", ".acr", ".alg", ".fls", ".lof", ".lot", ".out":
		contentType = "text/plain; charset=utf-8"
	case ".gz":
		contentType = "application/gzip"
	}
	etag := `"` + hash + `"`
	setDownloadHeaders(w, filename, contentType, attachment || contentType == "application/octet-stream")
	w.Header().Set("ETag", etag)
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) && ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
		w.Header().Del("Content-Type")
		w.Header().Del("Content-Length")
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if r.Method == http.MethodHead && r.Header.Get("Range") == "" {
		if !current.FinishedAt.Time.IsZero() {
			w.Header().Set("Last-Modified", current.FinishedAt.Time.UTC().Format(http.TimeFormat))
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		w.WriteHeader(http.StatusOK)
		return
	}
	var artifact []byte
	err = s.db.QueryRowContext(r.Context(), `SELECT a.content`+readableArtifacts+` AND a.name = $4`, buildID, projectID, userID, filename).Scan(&artifact)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	http.ServeContent(w, r, filename, current.FinishedAt.Time, bytes.NewReader(artifact))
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

func (s *Service) serveArchive(w http.ResponseWriter, r *http.Request, userID, projectID, buildID string) {
	rows, err := s.db.QueryContext(r.Context(), `SELECT a.name, a.content`+readableArtifacts+` ORDER BY a.name`, buildID, projectID, userID)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	defer rows.Close()
	bundle, err := archiveRows(rows)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	setDownloadHeaders(w, "output.zip", "application/zip", true)
	http.ServeContent(w, r, "output.zip", time.Time{}, bytes.NewReader(bundle))
}

func archiveRows(rows *sql.Rows) ([]byte, error) {
	var archive bytes.Buffer
	w := zip.NewWriter(&archive)
	entries := 0
	for rows.Next() {
		var name string
		var data []byte
		if err := rows.Scan(&name, &data); err != nil {
			return nil, err
		}
		if !validRelativePath(name) || strings.Contains(name, "/") || name == "output.zip" {
			return nil, errInvalidInput
		}
		entry, err := w.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
		if err != nil {
			return nil, err
		}
		if _, err := entry.Write(data); err != nil {
			return nil, err
		}
		entries++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if entries == 0 {
		return nil, sql.ErrNoRows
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
