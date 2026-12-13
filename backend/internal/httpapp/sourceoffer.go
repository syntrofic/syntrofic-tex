// Package sourceoffer serves the AGPL corresponding source of one running revision.
package httpapp

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	// SourceArchivePath is the unauthenticated download of the running revision.
	SourceArchivePath = "/source.tar.gz"
	// SourceNoticePath is the short AGPL notice that points at SourceArchivePath.
	SourceNoticePath = "/legal/source"

	// SourceAttributionSentence is the license notice stored in the archive and on SourceNoticePath.
	// scripts/archive-source.sh writes the same sentence.
	SourceAttributionSentence = "Syntrofic TeX is a modified version of Ayakaleaf Pro pro-v6.3.4 and is licensed under AGPL-3.0."

	markerName                 = "REVISION"
	attributionName            = "ATTRIBUTION"
	maxArchiveBytes      int64 = 512 << 20
	maxDecompressedBytes int64 = 2 << 30
	maxMarkerBytes             = 64
	maxAttributionBytes        = 4096
)

// Offer is a read-only corresponding-source archive for one revision.
type SourceOffer struct {
	path     string
	revision string
	info     os.FileInfo
}

// Absent is the handler used when no archive is configured.
func AbsentSourceOffer() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
}

// Open checks that path is a regular file whose revision marker equals revision.
func OpenSourceOffer(path, revision string) (*SourceOffer, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("source archive path must be absolute")
	}
	if !validRevision(revision) {
		return nil, fmt.Errorf("source revision %q is not a release revision", revision)
	}
	file, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat source archive: %w", err)
	}
	if info.Size() <= 0 || info.Size() > maxArchiveBytes {
		return nil, fmt.Errorf("source archive is %d bytes", info.Size())
	}
	if err := validateArchive(file, revision); err != nil {
		return nil, err
	}
	return &SourceOffer{path: path, revision: revision, info: info}, nil
}

func (o *SourceOffer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switch r.URL.Path {
	case SourceNoticePath:
		writeNotice(w, r, o.revision)
	case SourceArchivePath:
		o.serveArchive(w, r)
	default:
		http.NotFound(w, r)
	}
}

func writeNotice(w http.ResponseWriter, r *http.Request, revision string) {
	body := noticeText(revision)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = io.WriteString(w, body)
}

func noticeText(revision string) string {
	return SourceAttributionSentence + "\n" +
		"This program is free software under the GNU Affero General Public License, version 3.\n" +
		"The running revision is " + revision + ".\n" +
		"Corresponding source: " + SourceArchivePath + "\n" +
		"Upstream: https://github.com/ayaka-notes/ayakaleaf-pro/tree/pro-v6.3.4\n"
}

func (o *SourceOffer) serveArchive(w http.ResponseWriter, r *http.Request) {
	file, err := openRegular(o.path)
	if err != nil {
		http.Error(w, "corresponding source is unavailable", http.StatusServiceUnavailable)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !os.SameFile(o.info, info) || info.Size() != o.info.Size() || !info.ModTime().Equal(o.info.ModTime()) {
		http.Error(w, "corresponding source archive changed", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", `attachment; filename="syntrofic-tex-source.tar.gz"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Syntrofic-Revision", o.revision)
	http.ServeContent(w, r, "syntrofic-tex-source.tar.gz", info.ModTime(), file)
}

func validRevision(revision string) bool {
	if revision == "dev" {
		return true
	}
	body := revision
	if strings.HasSuffix(revision, "-dirty") {
		body = strings.TrimSuffix(revision, "-dirty")
	}
	if len(body) != 40 {
		return false
	}
	for _, char := range body {
		if char < '0' || (char > '9' && char < 'a') || char > 'f' {
			return false
		}
	}
	return true
}

func validateArchive(reader io.Reader, revision string) error {
	gzipReader, err := gzip.NewReader(reader)
	if err != nil {
		return fmt.Errorf("read source archive gzip: %w", err)
	}
	defer gzipReader.Close()
	archive := tar.NewReader(io.LimitReader(gzipReader, maxDecompressedBytes))
	sawRevision := false
	sawAttribution := false
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read source archive: %w", err)
		}
		name := header.Name
		checkName := name
		if header.Typeflag == tar.TypeDir {
			checkName = strings.TrimSuffix(name, "/")
		}
		if !allowedName(checkName) || rejectedName(checkName) {
			return fmt.Errorf("source archive member %q is not allowed", name)
		}
		switch header.Typeflag {
		case tar.TypeReg, tar.TypeRegA:
		case tar.TypeDir:
			continue
		default:
			return fmt.Errorf("source archive member %q is not a regular file", name)
		}
		switch name {
		case markerName:
			if sawRevision {
				return errors.New("source archive contains more than one revision marker")
			}
			body, err := readLimited(archive, maxMarkerBytes)
			if err != nil {
				return err
			}
			if string(body) != revision+"\n" {
				return fmt.Errorf("source archive revision does not match %s", revision)
			}
			sawRevision = true
		case attributionName:
			if sawAttribution {
				return errors.New("source archive contains more than one attribution")
			}
			body, err := readLimited(archive, maxAttributionBytes)
			if err != nil {
				return err
			}
			if !bytes.Contains(body, []byte(SourceAttributionSentence)) {
				return errors.New("source archive attribution is missing the Ayakaleaf Pro notice")
			}
			sawAttribution = true
		}
	}
	if !sawRevision || !sawAttribution {
		return errors.New("source archive is missing REVISION or ATTRIBUTION")
	}
	return nil
}

func readLimited(reader io.Reader, limit int) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(reader, int64(limit)+1))
	if err != nil {
		return nil, fmt.Errorf("read source archive member: %w", err)
	}
	if len(body) > limit {
		return nil, fmt.Errorf("source archive member exceeds %d bytes", limit)
	}
	return body, nil
}

func allowedName(name string) bool {
	if name == "" || strings.HasPrefix(name, "/") {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." || strings.Contains(part, "\\") {
			return false
		}
	}
	return true
}

func rejectedName(name string) bool {
	parts := strings.Split(name, "/")
	base := parts[len(parts)-1]
	lower := strings.ToLower(base)
	for _, part := range parts {
		switch part {
		case "node_modules", "dist", ".git":
			return true
		}
	}
	switch {
	case base == ".env" || strings.HasPrefix(base, ".env."):
		return true
	case strings.HasSuffix(lower, ".key"), strings.HasSuffix(lower, ".p12"), strings.HasSuffix(lower, ".pfx"):
		return true
	case lower == "saml-key.pem", lower == "id_rsa", lower == "id_dsa", lower == "id_ed25519", lower == "id_ecdsa", lower == "credentials.json":
		return true
	default:
		return false
	}
}
