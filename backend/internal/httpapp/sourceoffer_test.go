package httpapp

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
)

func TestCorrespondingSourceArchive(t *testing.T) {
	revision := strings.Repeat("a", 40) + "-dirty"
	path := writeArchive(t, revision, map[string]string{
		markerName:       revision + "\n",
		attributionName:  SourceAttributionSentence + "\n",
		"LICENSE":        "AGPL-3.0\n",
		"backend/go.mod": "module example\n",
		"backend/internal/buildinfo/buildinfo.go": "package buildinfo\n",
		"services/web/package.json":               "{}\n",
	})
	offer, err := OpenSourceOffer(path, revision)
	if err != nil {
		t.Fatal(err)
	}

	archive := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, SourceArchivePath, nil)
	offer.ServeHTTP(archive, request)
	if archive.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200", SourceArchivePath, archive.Code)
	}
	if got := archive.Header().Get("Content-Type"); got != "application/gzip" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := archive.Header().Get("X-Syntrofic-Revision"); got != revision {
		t.Errorf("revision header = %q", got)
	}
	if got := archive.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q", got)
	}
	members := readArchive(t, archive.Body.Bytes())
	if string(members[markerName]) != revision+"\n" {
		t.Fatalf("REVISION = %q", members[markerName])
	}
	if !bytes.Contains(members[attributionName], []byte(SourceAttributionSentence)) {
		t.Fatal("archive attribution missing the Ayakaleaf Pro notice")
	}
	for _, name := range []string{"LICENSE", "backend/go.mod", "backend/internal/buildinfo/buildinfo.go", "services/web/package.json"} {
		if _, ok := members[name]; !ok {
			t.Errorf("archive missing %s", name)
		}
	}

	notice := httptest.NewRecorder()
	offer.ServeHTTP(notice, httptest.NewRequest(http.MethodGet, SourceNoticePath, nil))
	if notice.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200", SourceNoticePath, notice.Code)
	}
	if !strings.Contains(notice.Body.String(), SourceAttributionSentence) || !strings.Contains(notice.Body.String(), revision) || !strings.Contains(notice.Body.String(), SourceArchivePath) {
		t.Fatalf("notice = %q", notice.Body.String())
	}
	if strings.Contains(notice.Body.String(), path) {
		t.Fatal("notice contains the archive filesystem path")
	}

	post := httptest.NewRecorder()
	offer.ServeHTTP(post, httptest.NewRequest(http.MethodPost, SourceArchivePath, nil))
	if post.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status %d, want 405", post.Code)
	}

	head := httptest.NewRecorder()
	offer.ServeHTTP(head, httptest.NewRequest(http.MethodHead, SourceArchivePath, nil))
	if head.Code != http.StatusOK || head.Body.Len() != 0 {
		t.Fatalf("HEAD status %d body %d", head.Code, head.Body.Len())
	}

	again := httptest.NewRecorder()
	offer.ServeHTTP(again, httptest.NewRequest(http.MethodGet, SourceArchivePath, nil))
	if again.Code != http.StatusOK || !bytes.Equal(again.Body.Bytes(), archive.Body.Bytes()) {
		t.Fatal("second download did not repeat the archive")
	}
}

func TestCorrespondingSourceRejectsMismatchedOrUnsafeArchives(t *testing.T) {
	revision := strings.Repeat("b", 40)
	path := writeArchive(t, revision, map[string]string{
		markerName:      revision + "\n",
		attributionName: SourceAttributionSentence + "\n",
		"LICENSE":       "AGPL-3.0\n",
	})
	if _, err := OpenSourceOffer(path, strings.Repeat("c", 40)); err == nil {
		t.Fatal("Open accepted an archive for a different revision")
	}

	secret := writeArchive(t, revision, map[string]string{
		markerName:      revision + "\n",
		attributionName: SourceAttributionSentence + "\n",
		"services/web/test/acceptance/files/saml-key.pem": "secret\n",
	})
	if _, err := OpenSourceOffer(secret, revision); err == nil {
		t.Fatal("Open accepted an archive containing a private key")
	}

	escaped := writeArchive(t, revision, map[string]string{
		markerName:      revision + "\n",
		attributionName: SourceAttributionSentence + "\n",
		"../REVISION":   "nope\n",
	})
	if _, err := OpenSourceOffer(escaped, revision); err == nil {
		t.Fatal("Open accepted an archive member that escapes the tree")
	}

	link := filepath.Join(t.TempDir(), "source.tar.gz")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenSourceOffer(link, revision); err == nil {
		t.Fatal("Open followed a symlink")
	}
	if _, err := OpenSourceOffer("source.tar.gz", revision); err == nil {
		t.Fatal("Open accepted a relative path")
	}

	ed25519Key := writeArchive(t, revision, map[string]string{
		markerName:        revision + "\n",
		attributionName:   SourceAttributionSentence + "\n",
		".ssh/id_ed25519": "secret\n",
	})
	if _, err := OpenSourceOffer(ed25519Key, revision); err == nil {
		t.Fatal("Open accepted an archive containing id_ed25519")
	}

	// Verify POSIX/GNU tar directory entries with trailing slash are accepted.
	dirArchive := filepath.Join(t.TempDir(), "with-dir.tar.gz")
	func() {
		f, err := os.Create(dirArchive)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		gz := gzip.NewWriter(f)
		tw := tar.NewWriter(gz)
		if err := tw.WriteHeader(&tar.Header{Name: "backend/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
			t.Fatal(err)
		}
		for _, item := range []struct{ name, body string }{
			{markerName, revision + "\n"},
			{attributionName, SourceAttributionSentence + "\n"},
			{"backend/go.mod", "module example\n"},
		} {
			if err := tw.WriteHeader(&tar.Header{Name: item.name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(item.body))}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write([]byte(item.body)); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
	}()
	offer, err := OpenSourceOffer(dirArchive, revision)
	if err != nil {
		t.Fatalf("Open rejected archive with trailing-slash TypeDir entry: %v", err)
	}
	// Verify in-place modification with changed mtime is detected.
	future := offer.info.ModTime().Add(10_000_000_000)
	if err := os.Chtimes(dirArchive, future, future); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	offer.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, SourceArchivePath, nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 after archive mtime changed, got %d", rec.Code)
	}
}

func TestCorrespondingSourceAbsent(t *testing.T) {
	response := httptest.NewRecorder()
	AbsentSourceOffer().ServeHTTP(response, httptest.NewRequest(http.MethodGet, SourceArchivePath, nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", response.Code)
	}
}

func TestArchiveScriptStatesAttribution(t *testing.T) {
	body, err := os.ReadFile(filepath.Join(repoRoot(t), "scripts", "archive-source.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(body, []byte(SourceAttributionSentence)) {
		t.Fatal("archive script does not state the Ayakaleaf Pro attribution")
	}
}

func TestReleaseSourceArchiveWhenConfigured(t *testing.T) {
	path := os.Getenv("SYNTROFIC_TEX_SOURCE_ARCHIVE")
	if path == "" {
		t.Skip("SYNTROFIC_TEX_SOURCE_ARCHIVE is unset")
	}
	revision := revisionMarker(t, path)
	offer, err := OpenSourceOffer(path, revision)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	offer.ServeHTTP(response, httptest.NewRequest(http.MethodGet, SourceArchivePath, nil))
	if response.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200", SourceArchivePath, response.Code)
	}
	members := readArchive(t, response.Body.Bytes())
	if string(members[markerName]) != revision+"\n" {
		t.Fatalf("REVISION = %q, want %s", members[markerName], revision)
	}
	if !bytes.Contains(members[attributionName], []byte(SourceAttributionSentence)) {
		t.Fatal("configured archive is missing the Ayakaleaf Pro notice")
	}
	for _, name := range []string{
		"LICENSE",
		"backend/go.mod",
		"backend/internal/buildinfo/buildinfo.go",
		"backend/frontend/build.sh",
		"services/web/package.json",
		"scripts/archive-source.sh",
	} {
		if _, ok := members[name]; !ok {
			t.Errorf("configured archive missing %s", name)
		}
	}
	for name := range members {
		if strings.Contains(name, "node_modules/") || strings.HasSuffix(name, "saml-key.pem") || strings.HasSuffix(name, ".key") {
			t.Errorf("configured archive contains %s", name)
		}
	}
	notice := httptest.NewRecorder()
	offer.ServeHTTP(notice, httptest.NewRequest(http.MethodGet, SourceNoticePath, nil))
	if notice.Code != http.StatusOK || !strings.Contains(notice.Body.String(), revision) || strings.Contains(notice.Body.String(), path) {
		t.Fatalf("notice status %d body %q", notice.Code, notice.Body.String())
	}
}

func writeArchive(t *testing.T, revision string, files map[string]string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "source.tar.gz")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	gzipWriter := gzip.NewWriter(file)
	archive := tar.NewWriter(gzipWriter)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sortStrings(names)
	for _, name := range names {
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

func readArchive(t *testing.T, body []byte) map[string][]byte {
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
			break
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
	return members
}

func revisionMarker(t *testing.T, path string) string {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	members := map[string][]byte{}
	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer gzipReader.Close()
	archive := tar.NewReader(gzipReader)
	for {
		header, err := archive.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Name != markerName {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(archive, maxMarkerBytes+1))
		if err != nil {
			t.Fatal(err)
		}
		members[header.Name] = data
	}
	body := string(members[markerName])
	revision, ok := strings.CutSuffix(body, "\n")
	if !ok || !validRevision(revision) {
		t.Fatalf("REVISION = %q", body)
	}
	return revision
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		script := filepath.Join(dir, "scripts", "archive-source.sh")
		module := filepath.Join(dir, "backend", "go.mod")
		if _, scriptErr := os.Stat(script); scriptErr == nil {
			if _, moduleErr := os.Stat(module); moduleErr == nil {
				return dir
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("repository root not found")
		}
		dir = parent
	}
}

func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}
