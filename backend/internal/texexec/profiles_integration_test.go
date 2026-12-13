package texexec

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"os"
	"regexp"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/texprofiles"
)

func TestSandboxCompileProfilesAndPNG(t *testing.T) {
	socket := os.Getenv("SYNTROFIC_TEX_TEST_DOCKER_SOCKET")
	alternate := os.Getenv("SYNTROFIC_TEX_TEST_ALTERNATE_IMAGE")
	converter := os.Getenv("SYNTROFIC_TEX_TEST_PNG2PDF_IMAGE")
	if socket == "" || alternate == "" || converter == "" {
		t.Skip("set the Linux gVisor Docker socket, a pinned TeX Live Basic image and PNG converter image")
	}
	const alternateName = "texlive-basic:2026.1"
	user := os.Getenv("SYNTROFIC_TEX_TEST_ALTERNATE_USER")
	profiles, err := json.Marshal([]texprofiles.Profile{{Name: alternateName, Image: alternate, User: user}})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := texprofiles.Parse(string(profiles), "", converter, "")
	if err != nil {
		t.Fatal(err)
	}
	executor, err := New(socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = executor.Close(context.Background()) })
	executor.SetCompileProfiles(catalog)
	if err := executor.Check(t.Context()); err != nil {
		t.Fatal(err)
	}

	rgba := image.NewNRGBA(image.Rect(0, 0, 512, 512))
	for y := range 512 {
		for x := range 512 {
			rgba.SetNRGBA(x, y, color.NRGBA{R: byte(x), G: byte(y), B: 255, A: byte(x + y)})
		}
	}
	var encoded bytes.Buffer
	encoder := png.Encoder{CompressionLevel: png.NoCompression}
	if err := encoder.Encode(&encoded, rgba); err != nil {
		t.Fatal(err)
	}
	if encoded.Len() < catalog.PNG().MinBytes {
		t.Fatal("fixture is smaller than the conversion threshold")
	}
	project := projects.Snapshot{ProjectID: "png-sandbox-test", RootDocumentPath: "main.tex", Compiler: "pdflatex", Files: []projects.SnapshotFile{
		{Path: "main.tex", Kind: "doc", Content: []byte(`\documentclass{article}
\usepackage{graphicx}
\pdfobjcompresslevel=0
\begin{document}
\IfFileExists{ctexart.cls}{\typeout{FIXTURE TeX Live Full}}{\typeout{FIXTURE TeX Live Basic}}
\newsavebox{\testimage}
\sbox{\testimage}{\includegraphics{art/alpha.PNG}}
\typeout{FIXTURE Natural image width \the\wd\testimage}
\includegraphics[width=2cm]{art/alpha.PNG}
\end{document}
`)},
		{Path: "art/alpha.PNG", Kind: "file", Content: encoded.Bytes()},
	}}
	compile := func(snapshot projects.Snapshot) compilejobs.Result {
		t.Helper()
		execution, ok := catalog.Execution(snapshot.ImageName, snapshot.Compiler, snapshot.Png2PDF)
		if !ok {
			t.Fatal("missing compile profile")
		}
		result, err := executor.Compile(t.Context(), compilejobs.Input{Snapshot: snapshot, Execution: execution})
		if err != nil || result.Status != compilejobs.StatusSuccess || result.OptimizationFallback {
			t.Fatalf("compile status %s fallback %v: %v\n%s", result.Status, result.OptimizationFallback, err, result.Files["output.log"])
		}
		return result
	}
	original := compile(project)
	if !bytes.Contains(original.Files["output.log"], []byte("FIXTURE TeX Live Full")) {
		t.Fatal("default did not use the pinned full TeX Live profile")
	}
	project.ImageName = alternateName
	basic := compile(project)
	if !bytes.Contains(basic.Files["output.log"], []byte("FIXTURE TeX Live Basic")) {
		t.Fatal("the selected image is still using the default toolchain")
	}
	project.ImageName, project.Png2PDF = "", true
	optimized := compile(project)
	if bytes.Contains(original.Files["output.pdf"], []byte("/Subtype /Form")) ||
		!bytes.Contains(optimized.Files["output.pdf"], []byte("/Subtype /Form")) ||
		!bytes.Contains(optimized.Files["output.pdf"], []byte("/SMask")) {
		t.Fatal("optimized compile did not include an alpha-preserving PDF image")
	}
	width := regexp.MustCompile(`FIXTURE Natural image width ([0-9.]+)pt`)
	before, after := width.FindSubmatch(original.Files["output.log"]), width.FindSubmatch(optimized.Files["output.log"])
	if len(before) != 2 || len(after) != 2 || !bytes.Equal(before[1], after[1]) {
		t.Fatalf("optimization changed the natural width: %q vs %q", before, after)
	}
	executor.socket = "/nonexistent/docker.sock"
	executor.dockerAPI = newDockerAPIClient("/nonexistent/docker.sock")
	if plan, err := executor.preparePNGOverlays(t.Context(), catalog.PNG(), project, nil); err != nil || plan == nil || len(plan.cached) == 0 {
		t.Fatalf("a repeated compile reopened the converter sandbox: %v", err)
	}
}
