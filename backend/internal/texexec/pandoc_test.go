package texexec

import (
	"archive/zip"
	"bytes"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestPinnedPandocConversions(t *testing.T) {
	socket := os.Getenv("SYNTROFIC_TEX_TEST_DOCKER_SOCKET")
	if socket == "" || os.Getenv("SYNTROFIC_TEX_TEST_PANDOC") != "1" {
		t.Skip("set the local gVisor Docker socket and enable the pinned Pandoc integration test")
	}
	executor, err := New(socket)
	if err != nil {
		t.Fatal(err)
	}
	if err := executor.CheckPandoc(t.Context()); err != nil {
		t.Fatal(err)
	}
	run := func(input compilejobs.ConversionInput) []byte {
		t.Helper()
		output, err := executor.ConvertDocument(t.Context(), input)
		if err != nil || output.Message != "" || len(output.Artifact) == 0 {
			t.Fatalf("conversion failed: %s, %v", output.Message, err)
		}
		return output.Artifact
	}
	readZip := func(data []byte) map[string][]byte {
		t.Helper()
		archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		result := make(map[string][]byte)
		for _, f := range archive.File {
			reader, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			result[f.Name], err = io.ReadAll(reader)
			reader.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	markdown := run(compilejobs.ConversionInput{Format: "markdown", Document: []byte("# 第一章\n\n中文正文与 $x^2$。\n")})
	if tex := string(readZip(markdown)["main.tex"]); !strings.Contains(tex, "中文正文") || !strings.Contains(tex, "\\section") {
		t.Fatal("Markdown did not produce a standalone LaTeX project")
	}
	var img bytes.Buffer
	tile := image.NewRGBA(image.Rect(0, 0, 2, 2))
	tile.Set(0, 0, color.RGBA{R: 255, A: 255})
	if err := png.Encode(&img, tile); err != nil {
		t.Fatal(err)
	}
	source := projects.Snapshot{
		RootDocumentPath: "chapters/paper.tex",
		Files: []projects.SnapshotFile{
			{Path: "chapters/paper.tex", Content: []byte(`\documentclass{article}
\usepackage{graphicx}
\begin{document}
\section{Local round trip}
\input{chapters/part.tex}
\includegraphics[width=1cm]{media/tile.png}
\end{document}`)},
			{Path: "chapters/part.tex", Content: []byte("Chinese text 中文正文. Inline math $x^2$.")},
			{Path: "media/tile.png", Content: img.Bytes()},
		},
	}
	for _, format := range []string{"markdown", "html", "docx"} {
		t.Run(format, func(t *testing.T) {
			data := run(compilejobs.ConversionInput{Format: format, Snapshot: source})
			contents := readZip(data)
			main := map[string]string{"markdown": "main.md", "html": "main.html", "docx": "word/document.xml"}[format]
			if !bytes.Contains(contents[main], []byte("中文正文")) {
				t.Fatalf("%s omitted the included UTF-8 source", main)
			}
			if !slices.ContainsFunc(zipContents(contents), func(data []byte) bool {
				return bytes.Equal(data, img.Bytes())
			}) {
				t.Fatal("export did not preserve embedded media")
			}
			if format == "docx" {
				imported := readZip(run(compilejobs.ConversionInput{Format: "docx", Document: data}))
				if !bytes.Contains(imported["main.tex"], []byte("中文正文")) ||
					!slices.ContainsFunc(zipContents(imported), func(data []byte) bool {
						return bytes.Equal(data, img.Bytes())
					}) {
					t.Fatal("DOCX round trip lost text or media")
				}
			}
		})
	}
	failed, err := executor.ConvertDocument(t.Context(), compilejobs.ConversionInput{
		Format: "docx", Document: []byte("not a DOCX file"),
	})
	if err != nil || failed.Message == "" || len(failed.Artifact) != 0 {
		t.Fatalf("Pandoc rejected an invalid DOCX without readable diagnostics: %v", err)
	}
}

func zipContents(entries map[string][]byte) [][]byte {
	out := make([][]byte, 0, len(entries))
	for _, contents := range entries {
		out = append(out, contents)
	}
	return out
}
