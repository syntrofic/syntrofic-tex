package projects

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	MaxArchiveBytes             = 50 << 20
	maxArchiveUncompressedBytes = 6 * MaxArchiveBytes
	maxAttachmentBytes          = MaxArchiveBytes
	maxImportDepth              = 200
	maxEditableChars            = 2 << 20
)

var (
	errInvalidZIP     = errors.New("Invalid ZIP file")
	errEmptyZIP       = errors.New("Empty ZIP file")
	errZIPTooLarge    = errors.New("The ZIP file contains too much uncompressed data or too many files")
	ErrUploadTooLarge = errors.New("File is too large")
	drivePath         = regexp.MustCompile(`^[A-Za-z]:`)
	latexClass        = regexp.MustCompile(`(?m)^[\t ]*\\documentclass`)
	latexTitle        = regexp.MustCompile(`\\[tT]itle\*?\s*[\{\[]([^\}\]\r\n]+)[\}\]]`)
)

type archiveEntry struct {
	path string
	file *zip.File
}

// ImportZIP creates a project from a bounded ZIP archive. The entire project tree
// and its database attachments become visible in one transaction.
func (s *Service) ImportZIP(ctx context.Context, userID, filename string, archive io.ReaderAt, size int64) (string, error) {
	return s.importZip(ctx, userID, filename, archive, size, "", nil)
}

// ImportConvertedDocument stores a Pandoc-created project, including its
// LuaLaTeX setting, in the same transaction as the converted files.
func (s *Service) ImportConvertedDocument(ctx context.Context, userID, archiveName string, archive io.ReaderAt, size int64) (string, error) {
	return s.importZip(ctx, userID, archiveName, archive, size, "lualatex", nil)
}

func (s *Service) importZip(ctx context.Context, userID, filename string, archive io.ReaderAt, size int64, compiler string, link func(*sql.Tx, string, int64) error) (string, error) {
	return s.importConfiguredZIP(ctx, userID, filename, archive, size, compiler, "", link != nil, link)
}

// ImportPrefilled uses the ordinary ZIP reader, validation and private image
// store. Selected project settings are committed together with the new files.
func (s *Service) ImportPrefilled(ctx context.Context, userID, name, compiler, mainDocument string, explicitName bool, archive io.ReaderAt, size int64) (string, error) {
	if compiler != "" && !slices.Contains([]string{"pdflatex", "latex", "xelatex", "lualatex"}, compiler) {
		return "", ErrInvalid
	}
	return s.importConfiguredZIP(ctx, userID, name+".zip", archive, size, compiler, mainDocument, explicitName, nil)
}

func (s *Service) importConfiguredZIP(ctx context.Context, userID, filename string, archive io.ReaderAt, size int64,
	compiler, mainDocument string, preserveName bool, link func(*sql.Tx, string, int64) error,
) (string, error) {
	if err := invalidOwner(userID); err != nil {
		return "", err
	}
	if size > MaxArchiveBytes {
		return "", ErrUploadTooLarge
	}
	entries, err := planArchive(archive, size)
	if err != nil {
		return "", err
	}
	name, err := archiveProjectName(filename)
	if err != nil {
		return "", err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var owner string
	err = tx.QueryRowContext(ctx, `SELECT id FROM syntrofic_tex.users WHERE id = $1 AND NOT suspended FOR UPDATE`, userID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrForbidden
	}
	if err != nil {
		return "", err
	}

	projectID, rootID := id(), id()
	if err := s.createEmptyTree(ctx, tx, userID, name, projectID, rootID); err != nil {
		return "", err
	}

	stagedImages := []string{}
	commitStarted := false
	defer func() {
		// Retain objects on ambiguous commit failures. A committed entry must never point
		// to an object deleted by a compensating request.
		if !commitStarted {
			s.discardStagedImages(stagedImages)
		}
	}()

	folders := map[string]string{".": rootID}
	var patch treePatch
	var main, fallback, selectedMain, selectedBasename importRoot
	mainDocument = strings.TrimPrefix(strings.Trim(mainDocument, "'"), "/")
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		entryID := id()
		parentID := folders[path.Dir(entry.path)]
		basename := path.Base(entry.path)
		if entry.file == nil {
			patch.entries = append(patch.entries, treeEntryRow{
				id:       entryID,
				parentID: parentID,
				kind:     "folder",
				name:     basename,
			})
			folders[entry.path] = entryID
			continue
		}

		data, err := readEntry(entry.file)
		if err != nil {
			return "", err
		}
		kind, contentType := classifyImport(basename, data)
		if kind == "doc" {
			patch.entries = append(patch.entries, treeEntryRow{
				id:       entryID,
				parentID: parentID,
				kind:     kind,
				name:     basename,
				hasBody:  true,
				body:     string(data),
			})
			candidate := importRoot{id: entryID, path: entry.path, size: len(data)}
			if mainDocument != "" && rootExtension(basename) {
				if entry.path == mainDocument {
					selectedMain = candidate
				} else if basename == path.Base(mainDocument) && selectedBasename.id == "" {
					selectedBasename = candidate
				}
			}
			if rootExtension(basename) {
				preamble := data[:min(len(data), 30_000)]
				if latexClass.Match(preamble) && candidate.priorityBefore(main) {
					if title := latexTitle.FindSubmatch(preamble); len(title) == 2 {
						candidate.title = string(title[1])
					}
					main = candidate
				}
				if path.Dir(entry.path) == "." && candidate.priorityBefore(fallback) {
					fallback = candidate
				}
			}
			continue
		}

		entryRow, attRow, objectID, err := s.prepareAttachment(ctx, entryID, parentID, basename, kind, contentType, data)
		if objectID != "" {
			stagedImages = append(stagedImages, objectID)
		}
		if err != nil {
			return "", err
		}
		patch.entries = append(patch.entries, entryRow)
		patch.attachments = append(patch.attachments, attRow)
		if objectID != "" {
			patch.blobs = append(patch.blobs, treeBlobRow{digest: objectID, size: attRow.byteSize})
		}
	}
	if _, err := applyTreePatchTx(ctx, tx, projectID, patch); err != nil {
		return "", err
	}
	if main.id == "" {
		main = fallback
	}
	if !preserveName {
		if title, err := projectName(main.title); err == nil {
			name = title
		}
	}
	if selectedMain.id != "" {
		main = selectedMain
	} else if selectedBasename.id != "" {
		main = selectedBasename
	}
	name, err = uniqueImportName(ctx, tx, userID, projectID, name)
	if err != nil {
		return "", err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE syntrofic_tex.projects SET name = $2, root_doc_id = $3, compiler = coalesce(nullif($4, ''), compiler)
		WHERE id = $1`, projectID, name, stringPointer(main.id), compiler)
	if err != nil {
		return "", err
	}
	if link != nil {
		if err := link(tx, projectID, 1); err != nil {
			return "", err
		}
	}
	commitStarted = true
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return projectID, nil
}

func (s *Service) createEmptyTree(ctx context.Context, tx *sql.Tx, userID, name, projectID, rootID string) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.projects (id,owner_id,name,last_updated_by,image_name,spell_check_language)
		VALUES ($1,$2,$3,$2,$4,coalesce(
		    (SELECT settings->>'spellCheckLanguage' FROM syntrofic_tex.user_preferences WHERE user_id=$2),
		    'en_US'
		))`, projectID, userID, name, s.compile.Default().Name); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_members (project_id,user_id,role) VALUES ($1,$2,'owner')`, projectID, userID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_entries (project_id,id,kind,name)
		VALUES ($1,$2,'folder','rootFolder')`, projectID, rootID)
	return err
}

func archiveProjectName(filename string) (string, error) {
	base := path.Base(strings.ReplaceAll(filename, "\\", "/"))
	ext := path.Ext(base)
	if !strings.EqualFold(ext, ".zip") {
		return "", errInvalidZIP
	}
	name, err := projectName(strings.TrimSuffix(base, ext))
	if err != nil {
		return "", errInvalidZIP
	}
	return name, nil
}

func uniqueImportName(ctx context.Context, tx *sql.Tx, userID, projectID, name string) (string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT p.name FROM syntrofic_tex.project_members m JOIN syntrofic_tex.projects p ON p.id=m.project_id
		WHERE m.user_id=$1 AND p.id <> $2 AND p.deleted_at IS NULL`, userID, projectID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	used := map[string]bool{}
	for rows.Next() {
		var existing string
		if err := rows.Scan(&existing); err != nil {
			return "", err
		}
		used[existing] = true
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	base := name
	for suffix := 1; used[name]; suffix++ {
		tail := fmt.Sprintf(" (%d)", suffix)
		limit := 150 - len(tail)
		chars := 0
		prefix := base
		for i, r := range base {
			chars++
			if r > 0xffff {
				chars++
			}
			if chars > limit {
				prefix = base[:i]
				break
			}
		}
		name = prefix + tail
	}
	return name, nil
}

type importRoot struct {
	id, path, title string
	size            int
}

func (r importRoot) priorityBefore(other importRoot) bool {
	if other.id == "" {
		return true
	}
	depth := strings.Count(r.path, "/")
	otherDepth := strings.Count(other.path, "/")
	return depth < otherDepth || depth == otherDepth && (r.size < other.size || r.size == other.size && r.path < other.path)
}

func rootExtension(filename string) bool {
	switch strings.ToLower(path.Ext(filename)) {
	case ".tex", ".rtex", ".ltx", ".rnw":
		return true
	}
	return false
}

func planArchive(archive io.ReaderAt, size int64) ([]archiveEntry, error) {
	r, err := zip.NewReader(archive, size)
	if r == nil || err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		return nil, errInvalidZIP
	}
	if len(r.File) > maxProjectEntries*10 {
		return nil, errZIPTooLarge
	}
	names := map[string]*zip.File{}
	explicit := map[string]bool{}
	total := uint64(0)
	count := 0
	for _, file := range r.File {
		isFolder := file.Mode().Type() == fs.ModeDir
		parts, err := archivePath(file.Name, isFolder)
		if err != nil {
			return nil, errInvalidZIP
		}
		if ignoreEntry(parts) {
			continue
		}
		if !isFolder && !file.Mode().IsRegular() {
			return nil, errInvalidZIP
		}
		name := strings.Join(parts, "/")
		previous, exists := names[name]
		if explicit[name] || (exists && previous == nil && !isFolder) {
			return nil, errInvalidZIP
		}
		explicit[name] = true
		if isFolder {
			names[name] = nil
		} else {
			if file.UncompressedSize64 > maxAttachmentBytes || file.UncompressedSize64 > maxArchiveUncompressedBytes-total {
				return nil, errZIPTooLarge
			}
			total += file.UncompressedSize64
			count++
			names[name] = file
		}
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if file, exists := names[parent]; exists && file != nil {
				return nil, errInvalidZIP
			}
			names[parent] = nil
		}
		if len(names) > maxProjectEntries {
			return nil, errZIPTooLarge
		}
	}
	if count == 0 {
		return nil, errEmptyZIP
	}
	wrapper := soleTopLevelFolder(names)
	result := make([]archiveEntry, 0, len(names))
	for name, file := range names {
		if name == wrapper {
			continue
		}
		if wrapper != "" {
			name = strings.TrimPrefix(name, wrapper+"/")
		}
		result = append(result, archiveEntry{name, file})
	}
	slices.SortFunc(result, func(a, b archiveEntry) int { return strings.Compare(a.path, b.path) })
	return result, nil
}

func soleTopLevelFolder(names map[string]*zip.File) string {
	var root string
	for name, file := range names {
		if strings.ContainsRune(name, '/') {
			continue
		}
		if file != nil || root != "" {
			return ""
		}
		root = name
	}
	return root
}

func archivePath(name string, isFolder bool) ([]string, error) {
	name = strings.ReplaceAll(name, "\\", "/")
	if isFolder {
		name = strings.TrimSuffix(name, "/")
	}
	if len(name) > 4096 || drivePath.MatchString(name) || !utf8.ValidString(name) {
		return nil, errInvalidZIP
	}
	parts := strings.Split(name, "/")
	if len(parts) > maxImportDepth {
		return nil, errInvalidZIP
	}
	for _, part := range parts {
		if !validEntryName(part) {
			return nil, errInvalidZIP
		}
	}
	return parts, nil
}

func ignoreEntry(parts []string) bool {
	for _, part := range parts {
		part = strings.ToLower(part)
		switch part {
		case "__macosx", "venv", ".git", ".ds_store":
			return true
		}
	}
	return false
}

func readEntry(file *zip.File) ([]byte, error) {
	reader, err := file.Open()
	if err != nil {
		return nil, errInvalidZIP
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, int64(file.UncompressedSize64)+1))
	if err != nil || uint64(len(data)) != file.UncompressedSize64 {
		return nil, errInvalidZIP
	}
	return data, nil
}

func classifyImport(name string, data []byte) (string, string) {
	contentType := http.DetectContentType(data)
	ext := strings.ToLower(path.Ext(name))
	switch ext {
	case ".avif", ".bmp", ".emf", ".eps", ".gif", ".heic", ".heif", ".ico", ".jfif", ".jpeg", ".jpg", ".jxl", ".pbm", ".pgm", ".png", ".pnm", ".ppm", ".psd", ".svg", ".svgz", ".tif", ".tiff", ".webp", ".wmf":
		return "image", contentType
	}
	if strings.HasPrefix(contentType, "image/") || bytes.HasPrefix(data, []byte("II*\x00")) || bytes.HasPrefix(data, []byte("MM\x00*")) ||
		bytes.HasPrefix(data, []byte("8BPS")) || looksLikeSVG(data) {
		return "image", contentType
	}
	if rootExtension(name) || slices.Contains(editableExtensions, ext) || slices.Contains(editableNames, strings.ToLower(name)) {
		if ValidDocumentText(data) {
			return "doc", "text/plain; charset=utf-8"
		}
	}
	if contentType == "application/pdf" {
		return "file", contentType
	}
	return "file", "application/octet-stream"
}

// ValidDocumentText applies the normal editable text limits to imported source.
func ValidDocumentText(data []byte) bool {
	return len(data) <= maxEditableChars*3 && utf8.Valid(data) && bytes.IndexByte(data, 0) == -1 && utf16Length(string(data)) < maxEditableChars
}

// Defaults mirror libraries/overleaf-editor-core/lib/text_file_defaults.js.
var editableExtensions = strings.Fields(`.tex .latex .sty .cls .bst .bib .bibtex .txt .tikz .mtx .rtex .md .asy .lbx .bbx .cbx .m .lco .dtx .ins .ist .def .clo .ldf .rmd .qmd .lua .py .gv .mf .yml .yaml .lhs .lean .lean4 .hs .mk .xmpdata .cfg .rnw .ltx .inc`)
var editableNames = []string{"latexmkrc", ".latexmkrc", "makefile", "gnumakefile"}

type uploadResult struct {
	Success   bool   `json:"success"`
	ProjectID string `json:"project_id,omitempty"`
	Error     string `json:"error,omitempty"`
}

// ReceiveProjectUpload reads the upstream Uppy single-file request.
func ReceiveProjectUpload(w http.ResponseWriter, r *http.Request) (multipart.File, int64, string, error) {
	part, err := receiveUploadPart(w, r)
	if err != nil {
		return nil, 0, "", err
	}
	name := r.MultipartForm.Value["name"]
	if len(name) != 1 || name[0] == "" {
		return nil, 0, "", ErrInvalid
	}
	file, err := part.Open()
	return file, part.Size, name[0], err
}

func receiveUploadPart(w http.ResponseWriter, r *http.Request) (*multipart.FileHeader, error) {
	r.Body = http.MaxBytesReader(w, r.Body, MaxArchiveBytes+(1<<20))
	if err := r.ParseMultipartForm(512 << 10); err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			return nil, ErrUploadTooLarge
		}
		return nil, ErrInvalid
	}
	files := r.MultipartForm.File["qqfile"]
	if len(files) != 1 {
		return nil, ErrInvalid
	}
	if files[0].Size > MaxArchiveBytes {
		return nil, ErrUploadTooLarge
	}
	return files[0], nil
}

func (s *Service) uploadZIP(w http.ResponseWriter, r *http.Request, userID string) error {
	f, size, name, err := ReceiveProjectUpload(w, r)
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	if err != nil {
		writeUploadError(w, err)
		return nil
	}
	defer f.Close()
	projectID, err := s.ImportZIP(r.Context(), userID, name, f, size)
	if err != nil {
		writeUploadError(w, err)
		return nil
	}
	return writeJSON(w, uploadResult{Success: true, ProjectID: projectID})
}

func writeUploadError(w http.ResponseWriter, err error) {
	status, message := http.StatusInternalServerError, "Upload failed"
	switch {
	case errors.Is(err, errInvalidZIP), errors.Is(err, errEmptyZIP), errors.Is(err, errZIPTooLarge), errors.Is(err, errImageRejected):
		status, message = http.StatusUnprocessableEntity, err.Error()
	case errors.Is(err, ErrInvalid):
		status, message = http.StatusBadRequest, "Invalid upload"
	case errors.Is(err, ErrUploadTooLarge):
		status, message = http.StatusRequestEntityTooLarge, err.Error()
	case errors.Is(err, ErrImageStoreUnavailable):
		status, message = http.StatusServiceUnavailable, err.Error()
	case errors.Is(err, ErrForbidden):
		status, message = http.StatusForbidden, http.StatusText(http.StatusForbidden)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = writeJSON(w, uploadResult{Error: message})
}
