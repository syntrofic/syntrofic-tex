package texexec

import (
	"bytes"
	"image/jpeg"
	"os"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestPinnedTemplatePreviews(t *testing.T) {
	socket := os.Getenv("SYNTROFIC_TEX_TEST_DOCKER_SOCKET")
	image := os.Getenv("SYNTROFIC_TEX_TEST_POPPLER_IMAGE")
	if socket == "" || image == "" {
		t.Skip("set the local gVisor Docker socket and immutable Poppler image ID")
	}
	tex, err := New(socket)
	if err != nil {
		t.Fatal(err)
	}
	renderer, err := tex.WithTemplatePreviews(t.Context(), image)
	if err != nil {
		t.Fatal(err)
	}
	result, err := tex.Compile(t.Context(), compilejobs.Input{Snapshot: projects.Snapshot{
		Compiler: "pdflatex", RootDocumentPath: "main.tex",
		Files: []projects.SnapshotFile{{Path: "main.tex", Content: []byte(
			`\documentclass{article}
\begin{document}
Template preview generated in gVisor.
\end{document}`)}},
	}})
	if err != nil || result.Status != compilejobs.StatusSuccess {
		t.Fatalf("compile fixture: %s %v", result.Status, err)
	}
	preview, thumbnail, err := renderer.RenderTemplatePreviews(t.Context(), result.Files["output.pdf"])
	if err != nil {
		t.Fatal(err)
	}
	for width, raster := range map[int][]byte{794: preview, 190: thumbnail} {
		image, err := jpeg.Decode(bytes.NewReader(raster))
		if err != nil || image.Bounds().Dx() != width {
			t.Fatalf("decode %d px preview: %v", width, err)
		}
	}
}
