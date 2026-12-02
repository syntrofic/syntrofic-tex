package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/buildinfo"
	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/sourceoffer"
)

func TestCorrespondingSourceUsesArchiveEnv(t *testing.T) {
	if buildinfo.Revision != "dev" {
		t.Fatalf("development revision = %q, want dev", buildinfo.Revision)
	}
	application := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "application", http.StatusTeapot)
	})

	t.Setenv("SYNTROFIC_TEX_SOURCE_ARCHIVE", "")
	handler, err := correspondingSource(buildinfo.Revision)
	if err != nil {
		t.Fatal(err)
	}
	unset := httptest.NewRecorder()
	httpapp.NewHandler(nil, application, handler).ServeHTTP(unset, httptest.NewRequest(http.MethodGet, "/source.tar.gz", nil))
	if unset.Code != http.StatusNotFound {
		t.Fatalf("unset status %d, want 404", unset.Code)
	}

	t.Setenv("SYNTROFIC_TEX_SOURCE_ARCHIVE", writeSourceArchive(t, strings.Repeat("d", 40)))
	if _, err := correspondingSource(buildinfo.Revision); err == nil {
		t.Fatal("serve accepted a source archive for a different revision")
	}

	t.Setenv("SYNTROFIC_TEX_SOURCE_ARCHIVE", writeSourceArchive(t, buildinfo.Revision))
	handler, err = correspondingSource(buildinfo.Revision)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	httpapp.NewHandler(nil, application, handler).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/source.tar.gz", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("configured status %d, want 200", response.Code)
	}
	members := readSourceArchive(t, response.Body.Bytes())
	if string(members["REVISION"]) != buildinfo.Revision+"\n" {
		t.Fatalf("REVISION = %q", members["REVISION"])
	}
	if _, ok := members["backend/go.mod"]; !ok {
		t.Fatal("archive missing backend/go.mod")
	}
	if !bytes.Contains(members["ATTRIBUTION"], []byte(sourceoffer.AttributionSentence)) {
		t.Fatal("archive missing the Ayakaleaf Pro notice")
	}

	notice := httptest.NewRecorder()
	httpapp.NewHandler(nil, application, handler).ServeHTTP(notice, httptest.NewRequest(http.MethodGet, "/legal/source", nil))
	if notice.Code != http.StatusOK || !strings.Contains(notice.Body.String(), sourceoffer.AttributionSentence) || !strings.Contains(notice.Body.String(), "/source.tar.gz") {
		t.Fatalf("notice status %d body %q", notice.Code, notice.Body.String())
	}
}

func writeSourceArchive(t *testing.T, revision string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "source.tar.gz")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	gzipWriter := gzip.NewWriter(file)
	archive := tar.NewWriter(gzipWriter)
	files := map[string]string{
		"REVISION":       revision + "\n",
		"ATTRIBUTION":    sourceoffer.AttributionSentence + "\n",
		"backend/go.mod": "module example\n",
	}
	for _, name := range []string{"ATTRIBUTION", "REVISION", "backend/go.mod"} {
		body := []byte(files[name])
		header := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}
		if err := archive.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := archive.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func readSourceArchive(t *testing.T, body []byte) map[string][]byte {
	t.Helper()
	gzipReader, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer gzipReader.Close()
	archive := tar.NewReader(gzipReader)
	members := map[string][]byte{}
	for {
		header, err := archive.Next()
		if err == io.EOF {
			return members
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(archive)
		if err != nil {
			t.Fatal(err)
		}
		members[header.Name] = data
	}
}
