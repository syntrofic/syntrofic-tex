package openin

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"path"
	"strings"
	"unicode"
	"unicode/utf16"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

const defaultProjectName = "Open in Overleaf project"

const preamble = `\documentclass[12pt]{article}
\usepackage[english]{babel}
\usepackage{amsmath}
\usepackage{tikz}
\begin{document}
`

func prepareSnippet(content string) ([]byte, error) {
	content = strings.ReplaceAll(strings.ToValidUTF8(content, "\uFFFD"), "\r\n", "\n")
	wrapped := true
	for line := range strings.SplitSeq(content, "\n") {
		first := strings.TrimLeftFunc(line, func(r rune) bool { return unicode.IsSpace(r) || r == '\uFEFF' })
		if strings.HasPrefix(first, `\documentclass`) {
			wrapped = false
			break
		}
	}
	if wrapped {
		content = preamble + content + "\n\\end{document}"
	}
	data := []byte(content)
	if !projects.ValidDocumentText(data) {
		return nil, invalid("The snippet exceeds the editable document limit or contains invalid text")
	}
	return data, nil
}

type projectFile struct {
	Name string
	Data []byte
}

func buildZIP(files []projectFile) ([]byte, error) {
	var content bytes.Buffer
	writer := zip.NewWriter(&content)
	for _, file := range files {
		entry, err := writer.Create(file.Name)
		if err != nil {
			return nil, err
		}
		if _, err := entry.Write(file.Data); err != nil {
			return nil, err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	if content.Len() > projects.MaxArchiveBytes {
		return nil, projects.ErrUploadTooLarge
	}
	return content.Bytes(), nil
}

func (s *Service) create(ctx context.Context, user string, p params) (string, error) {
	name := defaultProjectName
	if p.ProjectName != "" {
		name = cleanProjectName(p.ProjectName)
	}
	selectedCompiler := ""
	switch p.Engine {
	case "latex_dvipdf", "latex":
		selectedCompiler = "latex"
	case "pdflatex", "xelatex", "lualatex":
		selectedCompiler = p.Engine
	}
	data, keepName, err := s.projectArchive(ctx, p)
	if err != nil {
		return "", err
	}
	id, err := s.projects.ImportPrefilled(ctx, user, name, selectedCompiler, p.Main, keepName || p.ProjectName != "",
		bytes.NewReader(data), int64(len(data)))
	if errors.Is(err, projects.ErrUploadTooLarge) {
		return "", invalid("The archive exceeds the project upload limit")
	}
	return id, err
}

func (s *Service) projectArchive(ctx context.Context, p params) ([]byte, bool, error) {
	if p.ZIP != "" {
		data, err := s.fetchFile(ctx, p.ZIP, projects.MaxArchiveBytes)
		if err != nil {
			return nil, false, err
		}
		if !isZIP(data) {
			return nil, false, invalid("zip_uri did not resolve to a zip archive")
		}
		return data, false, nil
	}
	if len(p.Files) == 0 {
		if p.Snippet == nil {
			return nil, false, invalid("no snippet, snip_uri or zip_uri provided")
		}
		data, err := snippetArchive(*p.Snippet)
		return data, true, err
	}
	if len(p.Files) > maxSnipURIs {
		return nil, false, invalid("too many snip_uri entries (maximum 50)")
	}
	files := make([]projectFile, 0, len(p.Files))
	remaining := int64(projects.MaxArchiveBytes)
	usedNames := make(map[string]int, len(p.Files))
	for i, source := range p.Files {
		data, err := s.fetchFile(ctx, source.URL, remaining)
		if err != nil {
			return nil, false, err
		}
		remaining -= int64(len(data))
		if isZIP(data) {
			if len(p.Files) == 1 {
				return data, false, nil
			}
			return nil, false, invalid("a zip archive must be the only snip_uri; use zip_uri for projects")
		}
		name, explicit := fileName(source, i)
		if len(p.Files) == 1 && !explicit {
			data, err := snippetArchive(string(data))
			return data, true, err
		}
		if len(p.Files) == 1 && strings.EqualFold(path.Ext(name), ".tex") {
			data, err = prepareSnippet(string(data))
			if err != nil {
				return nil, false, err
			}
		}
		name = uniqueArchiveName(name, usedNames)
		files = append(files, projectFile{Name: name, Data: data})
	}
	data, err := buildZIP(files)
	return data, false, err
}

func uniqueArchiveName(name string, seen map[string]int) string {
	key := strings.ToLower(name)
	seen[key]++
	if seen[key] == 1 {
		return name
	}
	ext := path.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for n := seen[key]; ; n++ {
		candidate := fmt.Sprintf("%s-%d%s", stem, n, ext)
		candKey := strings.ToLower(candidate)
		if seen[candKey] == 0 {
			seen[candKey] = 1
			return candidate
		}
	}
}

func snippetArchive(text string) ([]byte, error) {
	data, err := prepareSnippet(text)
	if err != nil {
		return nil, err
	}
	return buildZIP([]projectFile{{"main.tex", data}})
}

func isZIP(data []byte) bool { return bytes.HasPrefix(data, []byte{'P', 'K', '\x03', '\x04'}) }

func fileName(file sourceFile, index int) (string, bool) {
	if name := cleanFileName(file.Name); name != "" {
		return name, true
	}
	if parsed, err := url.Parse(normalizeRemoteURL(file.URL)); err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") {
		if name := cleanFileName(parsed.Path); name != "" {
			return name, false
		}
	}
	return fmt.Sprintf("snippet-%d.tex", index+1), false
}

func cleanFileName(candidate string) string {
	name := strings.TrimSpace(path.Base(strings.ReplaceAll(candidate, "\\", "/")))
	if name == "." || name == ".." || name == "/" {
		return ""
	}
	return name
}

func cleanProjectName(name string) string {
	units := 0
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == '\\' || unicode.IsControl(r) {
			return -1
		}
		units += utf16.RuneLen(r)
		if units > 150 {
			return -1
		}
		if r == '/' {
			return '-'
		}
		return r
	}, strings.TrimSpace(name)))
	if name == "" {
		return "Untitled"
	}
	return name
}

func (s *Service) fetchFile(ctx context.Context, raw string, cap int64) ([]byte, error) {
	raw = strings.TrimSpace(raw)
	if len(raw) >= 5 && strings.EqualFold(raw[:5], "data:") {
		return decodeDataURL(raw[5:], cap)
	}
	if s.fetch == nil {
		return nil, invalid("downloading from external URLs is not enabled on this server")
	}
	data, err := s.fetch(ctx, normalizeRemoteURL(raw), cap)
	if err != nil {
		return nil, invalid("could not download the requested file")
	}
	if int64(len(data)) > cap {
		return nil, invalid("The requested files exceed the project upload limit")
	}
	return data, nil
}

func normalizeRemoteURL(raw string) string {
	if strings.Contains(raw, "://") {
		return raw
	}
	return "http://" + raw
}

func decodeDataURL(value string, cap int64) ([]byte, error) {
	metadata, raw, ok := strings.Cut(value, ",")
	if !ok {
		return nil, invalid("invalid data url")
	}
	payload, err := url.PathUnescape(raw)
	if err != nil {
		payload = raw
	}
	if strings.Contains(strings.ToLower(metadata), ";base64") {
		// Unescaped '+' arrives as a space in an API query string or form.
		payload = strings.ReplaceAll(payload, " ", "+")
		payload = strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) {
				return -1
			}
			return r
		}, payload)
		if int64(len(payload)) > (cap+2)/3*4 {
			return nil, invalid("The data URL exceeds the project upload limit")
		}
		encoding := base64.RawStdEncoding.Strict()
		if strings.HasSuffix(payload, "=") {
			encoding = base64.StdEncoding.Strict()
		}
		data, err := encoding.DecodeString(payload)
		if err != nil {
			return nil, invalid("invalid base64 data url")
		}
		if int64(len(data)) > cap {
			return nil, invalid("The data URL exceeds the project upload limit")
		}
		return data, nil
	}
	if int64(len(payload)) > cap {
		return nil, invalid("The data URL exceeds the project upload limit")
	}
	return []byte(payload), nil
}
