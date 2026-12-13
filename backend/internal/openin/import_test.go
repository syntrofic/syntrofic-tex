package openin

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestPrefilledParametersMergeFormAndQuery(t *testing.T) {
	query := "/docs?engine=xelatex&name=Query&snip_uri[]=data:text/plain,first&snip_uri[]=data:text/plain,second&snip_name[]=first.tex&snip_name[]=notes.txt"
	r := httptest.NewRequest(http.MethodPost, query, strings.NewReader("name=Body&main_document=first.tex"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	p, err := parseParams(httptest.NewRecorder(), r)
	if err != nil || p.ProjectName != "Body" || p.Engine != "xelatex" || p.Main != "first.tex" ||
		len(p.Files) != 2 || p.Files[1].Name != "notes.txt" {
		t.Fatalf("wrong form normalization: %+v, %v", p, err)
	}

	r = httptest.NewRequest(http.MethodPost, "/docs?snip=Different", strings.NewReader(
		`{"encoded_snip":"A%2BB%0D%0A%E4%B8%AD","snip":"ignored","unknown":true}`))
	r.Header.Set("Content-Type", "application/json")
	p, err = parseParams(httptest.NewRecorder(), r)
	if err != nil || p.Snippet == nil || *p.Snippet != "A+B\r\n中" {
		t.Fatalf("incorrect encoded-snippet precedence: %v", err)
	}
	data, preserveName, err := (&Service{}).projectArchive(t.Context(), p)
	if err != nil || !preserveName {
		t.Fatalf("cannot construct snippet archive: %v", err)
	}
	files := archiveFiles(t, data)
	if text := files["main.tex"]; text != preamble+"A+B\n中\n\\end{document}" {
		t.Fatalf("snippet wrapper or line normalization changed: %s", text)
	}
}

func TestPrefilledUsesSharedRemoteBudgetAndArchiveMode(t *testing.T) {
	var calls int
	fetch := func(_ context.Context, target string, limit int64) ([]byte, error) {
		t.Helper()
		calls++
		switch calls {
		case 1:
			if target != "http://fixture.example:80/first.tex" || limit != projects.MaxArchiveBytes {
				t.Fatal("first download did not receive the original URL and full limit")
			}
			return []byte("first"), nil
		case 2:
			if target != "https://fixture.example/sub/notes.txt" || limit != projects.MaxArchiveBytes-5 {
				t.Fatal("next download did not inherit the remaining limit")
			}
			return []byte("second"), nil
		}
		t.Fatal("unexpected additional fetch")
		return nil, nil
	}
	s := &Service{fetch: fetch}
	data, preserveName, err := s.projectArchive(t.Context(), params{Files: []sourceFile{
		{URL: "fixture.example:80/first.tex", Name: "notes/explicit.tex"},
		{URL: "https://fixture.example/sub/notes.txt"},
	}})
	if err != nil || preserveName {
		t.Fatalf("could not assemble multiple source files: %v", err)
	}
	files := archiveFiles(t, data)
	if len(files) != 2 || files["explicit.tex"] != "first" || files["notes.txt"] != "second" {
		t.Fatal("the assembled project lost original filenames or contents")
	}

	raw := "data:application/zip;base64," + base64.StdEncoding.EncodeToString(data)
	v, preserveName, err := s.projectArchive(t.Context(), params{ZIP: raw, Files: []sourceFile{{URL: "ignored"}}})
	if err != nil || preserveName || !bytes.Equal(v, data) {
		t.Fatal("standalone ZIP must take precedence over snippets")
	}
	if _, _, err := s.projectArchive(t.Context(), params{Files: []sourceFile{{URL: raw}, {URL: raw}}}); err == nil {
		t.Fatal("nested archive mixed with other files was not rejected")
	}
	if _, err := decodeDataURL("text/plain;base64,@@@", 16); err == nil {
		t.Fatal("invalid base64 data URL was accepted")
	}
	if _, err := decodeDataURL("text/plain;base64,Gw==", 0); err == nil {
		t.Fatal("oversized data URL was accepted")
	}
	if data, err := decodeDataURL("text/plain;base64, +8=", 2); err != nil || !bytes.Equal(data, []byte{0xfb, 0xef}) {
		t.Fatalf("form-decoded base64 plus signs were lost: %v", err)
	}
}

func archiveFiles(t *testing.T, data []byte) map[string]string {
	t.Helper()
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, file := range archive.File {
		source, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(source)
		source.Close()
		if err != nil {
			t.Fatal(err)
		}
		files[file.Name] = string(data)
	}
	return files
}

func TestClientAddressAndFormLimit(t *testing.T) {
	if maxFormBytes != 50<<20 {
		t.Fatalf("maxFormBytes = %d, want %d", maxFormBytes, 50<<20)
	}
	req := httptest.NewRequest(http.MethodPost, "/docs", nil)
	req.RemoteAddr = "10.0.0.2:12345"
	req.Header.Set("X-Forwarded-For", "203.0.113.9, 10.0.0.1")

	t.Setenv("SYNTROFIC_TEX_TRUST_PROXY", "")
	if got := clientAddress(req); got != "10.0.0.2" {
		t.Fatalf("untrusted proxy clientAddress = %q, want 10.0.0.2", got)
	}

	t.Setenv("SYNTROFIC_TEX_TRUST_PROXY", "true")
	if got := clientAddress(req); got != "203.0.113.9" {
		t.Fatalf("trusted proxy clientAddress = %q, want 203.0.113.9", got)
	}
}

func TestDisambiguatesCollidingSnipBasenamesAndProxyProto(t *testing.T) {
	s, err := New(nil, nil, Config{
		Fetch: func(_ context.Context, raw string, _ int64) ([]byte, error) {
			return []byte("from:" + raw), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	archive, _, err := s.projectArchive(t.Context(), params{
		Files: []sourceFile{
			{URL: "https://host.example/a/fig.tex"},
			{URL: "https://host.example/b/fig.tex"},
		},
	})
	if err != nil {
		t.Fatalf("projectArchive with duplicate basenames failed: %v", err)
	}
	files := archiveFiles(t, archive)
	if files["fig.tex"] == "" || files["fig-2.tex"] == "" {
		t.Fatalf("expected disambiguated fig.tex and fig-2.tex, got %v", files)
	}

	req := httptest.NewRequest(http.MethodPost, "http://tex.example.com/docs", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	t.Setenv("SYNTROFIC_TEX_TRUST_PROXY", "true")
	if got := s.PublicOrigin(req); got != "https://tex.example.com" {
		t.Fatalf("PublicOrigin behind TLS proxy = %q, want https://tex.example.com", got)
	}
}
