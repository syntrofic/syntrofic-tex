package texexec

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
)

func buildTar(t *testing.T, entries []struct {
	name string
	body []byte
	flag byte
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		flag := e.flag
		if flag == 0 {
			flag = tar.TypeReg
		}
		if err := tw.WriteHeader(&tar.Header{
			Name:     e.name,
			Size:     int64(len(e.body)),
			Mode:     0644,
			Typeflag: flag,
		}); err != nil {
			t.Fatal(err)
		}
		if len(e.body) > 0 {
			if _, err := tw.Write(e.body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestNewAndCloseValidation(t *testing.T) {
	if _, err := New("relative/docker.sock"); err == nil {
		t.Fatal("expected relative socket path to fail")
	}
	if _, err := New("/tmp/bad\nsock"); err == nil {
		t.Fatal("expected newline in socket path to fail")
	}
	exec, err := New("")
	if err != nil || exec.socket != DefaultSocket {
		t.Fatalf("New(\"\") = (%+v, %v)", exec, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := exec.Close(ctx); err != nil {
		t.Fatalf("Close on idle executor: %v", err)
	}
}

func TestPythonImageReferenceLogStreamAndResultTar(t *testing.T) {
	validDigest := "sha256:" + strings.Repeat("a", 64)
	if !pythonImageReference.MatchString(PythonImage) || !pythonImageReference.MatchString(validDigest) {
		t.Fatal("rejected valid pinned Python image reference")
	}
	if pythonImageReference.MatchString("-badrepo@" + validDigest) {
		t.Fatal("accepted leading-hyphen Python image reference")
	}

	var lines []compilejobs.PythonLine
	stream := &pythonLogStream{
		publish: func(line compilejobs.PythonLine) error {
			lines = append(lines, line)
			return nil
		},
	}
	// Fragmented JSON lines, an oversized (>128KB) discarded line, and a valid trailing line.
	_, _ = stream.Write([]byte(`{"stream":"stdout","line":"hel`))
	_, _ = stream.Write([]byte("lo\"}\n"))
	_, _ = stream.Write([]byte(`{"stream":"stderr","line":"` + strings.Repeat("x", maxPythonFrameBytes+10) + "\"}\n"))
	_, _ = stream.Write([]byte(`{"stream":"stderr","line":"after"}` + "\n"))
	if len(lines) != 2 || lines[0].Line != "hello" || lines[1].Line != "after" {
		t.Fatalf("unexpected streamed Python lines: %+v", lines)
	}

	okTar := buildTar(t, []struct {
		name string
		body []byte
		flag byte
	}{
		{name: "result.json", body: []byte(`{"status":"success","imports":["numpy"],"paths":["plots/fig.pdf"]}`)},
		{name: "outputs/0", body: []byte("%PDF-1.4 figure")},
	})
	res, err := readPythonResult(okTar)
	if err != nil || res.Status != compilejobs.StatusSuccess || len(res.Files) != 1 || res.Files[0].Path != "plots/fig.pdf" {
		t.Fatalf("readPythonResult valid = (%+v, %v)", res, err)
	}

	traversalTar := buildTar(t, []struct {
		name string
		body []byte
		flag byte
	}{
		{name: "result.json", body: []byte(`{"status":"success","paths":["../escape.txt"]}`)},
		{name: "outputs/0", body: []byte("bad")},
	})
	if _, err := readPythonResult(traversalTar); err == nil {
		t.Fatal("accepted path traversal in Python output")
	}
}

func TestUnpackPandocSingleMultiAndDiagnostics(t *testing.T) {
	docxTar := buildTar(t, []struct {
		name string
		body []byte
		flag byte
	}{
		{name: "result/", flag: tar.TypeDir},
		{name: "result/result.docx", body: []byte("PK-docx-bytes")},
	})
	single, err := unpackPandoc(docxTar, "result.docx", true)
	if err != nil || string(single.Artifact) != "PK-docx-bytes" {
		t.Fatalf("unpackPandoc single = (%+v, %v)", single, err)
	}

	mdTar := buildTar(t, []struct {
		name string
		body []byte
		flag byte
	}{
		{name: "result/main.md", body: []byte("# Heading\n")},
		{name: "result/media/pic.png", body: []byte("png")},
	})
	multi, err := unpackPandoc(mdTar, "main.md", false)
	if err != nil || len(multi.Artifact) == 0 {
		t.Fatalf("unpackPandoc zip = (%+v, %v)", multi, err)
	}
	zr, err := zip.NewReader(bytes.NewReader(multi.Artifact), int64(len(multi.Artifact)))
	if err != nil || len(zr.File) != 2 {
		t.Fatalf("zip entries = (%v, %v)", zr, err)
	}

	errTar := buildTar(t, []struct {
		name string
		body []byte
		flag byte
	}{
		{name: "error", body: []byte("  syntax error at line 4 \n")},
	})
	diag, err := unpackPandoc(errTar, "main.tex", false)
	if err != nil || diag.Message != "syntax error at line 4" {
		t.Fatalf("unpackPandoc error diagnostics = (%+v, %v)", diag, err)
	}
}

func makeMinimalPNG(colorType, interlace byte, ppm uint32) []byte {
	var buf bytes.Buffer
	buf.WriteString("\x89PNG\r\n\x1a\n")
	writeChunk := func(kind string, payload []byte) {
		var sz [4]byte
		binary.BigEndian.PutUint32(sz[:], uint32(len(payload)))
		buf.Write(sz[:])
		buf.WriteString(kind)
		buf.Write(payload)
		buf.Write([]byte{0, 0, 0, 0}) // CRC ignored by header scanner
	}
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], 10)
	binary.BigEndian.PutUint32(ihdr[4:8], 10)
	ihdr[8] = 8
	ihdr[9] = colorType
	ihdr[12] = interlace
	writeChunk("IHDR", ihdr)
	if ppm > 0 {
		phys := make([]byte, 9)
		binary.BigEndian.PutUint32(phys[0:4], ppm)
		binary.BigEndian.PutUint32(phys[4:8], ppm)
		phys[8] = 1
		writeChunk("pHYs", phys)
	}
	writeChunk("IDAT", []byte{1, 2, 3})
	return buf.Bytes()
}

func TestPNGInspectionCacheAndDeterministicMtime(t *testing.T) {
	if slow, _, _ := inspectPNG(makeMinimalPNG(2, 0, 0)); slow {
		t.Fatal("non-interlaced RGB PNG without tRNS should not be flagged slow")
	}
	slow, xdpi, ydpi := inspectPNG(makeMinimalPNG(6, 0, 11811)) // ~300 DPI RGBA
	if !slow || xdpi != 300 || ydpi != 300 {
		t.Fatalf("RGBA 300dpi inspectPNG = (%v, %d, %d)", slow, xdpi, ydpi)
	}

	dir := t.TempDir()
	exec, err := New("/var/run/docker.sock")
	if err != nil {
		t.Fatal(err)
	}
	key := pngCacheKey{project: "p1", converter: "img", source: sha256.Sum256([]byte("png"))}
	candidates := map[string]pngCandidate{
		"0.png": {path: filepath.Join("figs", "a.png"), key: key},
	}
	pdfBytes := []byte("%PDF-1.5 converted")
	archive := buildTar(t, []struct {
		name string
		body []byte
		flag byte
	}{
		{name: "0.png.pdf", body: pdfBytes},
	})
	if err := exec.unpackPNGConversions(archive, dir, candidates); err != nil {
		t.Fatalf("unpackPNGConversions: %v", err)
	}
	if cached := exec.pngCache.get(key); !bytes.Equal(cached, pdfBytes) {
		t.Fatalf("pngCache missed converted PDF: %q", cached)
	}
	info, err := os.Stat(filepath.Join(dir, "figs", "a.png"))
	if err != nil {
		t.Fatal(err)
	}
	if info.ModTime().Before(stagedFileTime) || info.ModTime().After(stagedFileTime.Add(24*time.Hour)) {
		t.Fatalf("converted PNG mtime %v was not normalized to stagedFileTime window", info.ModTime())
	}
}

func TestParseSyncOutputAndWordCount(t *testing.T) {
	viewOut := []byte("SyncTeX result begin\nOutput:pdf\nPage:2\nh:72.5\nv:140.25\nW:10\nH:12\nSyncTeX result end\n")
	pdfPos, err := parseSyncOutput(viewOut, true)
	if err != nil || len(pdfPos.PDF) != 1 || pdfPos.PDF[0].Page != 2 || pdfPos.PDF[0].H != 72.5 {
		t.Fatalf("parseSyncOutput(fromCode=true) = (%+v, %v)", pdfPos, err)
	}

	editOut := []byte("SyncTeX result begin\nOutput:tex\nInput:/work/project/chapters/intro.tex\nLine:42\nColumn:7\nSyncTeX result end\n")
	codePos, err := parseSyncOutput(editOut, false)
	if err != nil || len(codePos.Code) != 1 || codePos.Code[0].File != "chapters/intro.tex" || codePos.Code[0].Line != 42 {
		t.Fatalf("parseSyncOutput(fromCode=false) = (%+v, %v)", codePos, err)
	}

	wcOut := []byte(strings.Join([]string{
		"Encoding: utf8",
		"Words in text: 1234",
		"Words in headers: 56",
		"Words outside text (captions, etc.): 78",
		"Number of headers: 9",
		"Number of floats/tables/figures: 3",
		"Number of math inlines: 12",
		"Number of math displayed: 4",
		"!!! File not found: missing.tex",
		"(errors:1)",
	}, "\n"))
	wc, err := parseWordCount(wcOut)
	if err != nil || wc.Encoding != "utf8" || wc.TextWords != 1234 || wc.HeadWords != 56 ||
		wc.Outside != 78 || wc.Headers != 9 || wc.Elements != 3 || wc.MathInline != 12 ||
		wc.MathDisplay != 4 || wc.Errors != 1 || !strings.Contains(wc.Messages, "missing.tex") {
		t.Fatalf("parseWordCount = (%+v, %v)", wc, err)
	}
}
