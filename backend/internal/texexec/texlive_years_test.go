package texexec

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/texprofiles"
)

func TestSandboxTeXLiveYears(t *testing.T) {
	socket := os.Getenv("SYNTROFIC_TEX_TEST_DOCKER_SOCKET")
	image2025 := os.Getenv("SYNTROFIC_TEX_TEST_TEXLIVE_2025_IMAGE")
	if socket == "" || image2025 == "" {
		t.Skip("set the Linux gVisor socket and an immutable TeX Live Full 2025 image")
	}
	const name2025 = "texlive-full:2025.1"
	profiles := []texprofiles.Profile{{Name: name2025, Image: image2025}}
	if local2026 := os.Getenv("SYNTROFIC_TEX_TEST_TEXLIVE_2026_IMAGE"); local2026 != "" {
		profiles = append(profiles, texprofiles.Profile{Name: texprofiles.DefaultName, Image: local2026})
	}
	config, err := json.Marshal(profiles)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := texprofiles.Parse(string(config), "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	executor, err := New(socket)
	if err != nil {
		t.Fatal(err)
	}
	executor.SetCompileProfiles(catalog)
	if err := executor.Check(t.Context()); err != nil {
		t.Fatal(err)
	}

	project := projects.Snapshot{
		ProjectID: "texlive-year-fixture", RootDocumentPath: "paper.tex", Compiler: "xelatex",
		Files: []projects.SnapshotFile{
			{Path: "paper.tex", Kind: "doc", Content: []byte(`\documentclass[UTF8,fontset=fandol]{ctexart}
\begin{document}
\input{chapters/intro.tex}
\bibliographystyle{plain}
\bibliography{references}
\end{document}
`)},
			{Path: "chapters/intro.tex", Kind: "doc", Content: []byte("First paragraph.\n\nSecond paragraph.\n第一节。中文引文 \\cite{knuth}。\n")},
			{Path: "references.bib", Kind: "doc", Content: []byte(`@book{knuth, author={Donald E. Knuth}, title={The TeXbook}, year={1984}, publisher={Addison-Wesley}}`)},
		},
	}
	for _, profile := range []struct {
		name string
		year string
	}{
		{name: name2025, year: "2025"},
		{name: texprofiles.DefaultName, year: "2026"},
	} {
		t.Run(profile.year, func(t *testing.T) {
			project.ImageName = profile.name
			execution, ok := catalog.Execution(project.ImageName, project.Compiler, false)
			if !ok {
				t.Fatal("the selected profile is not available")
			}
			result, err := executor.Compile(t.Context(), compilejobs.Input{Snapshot: project, Execution: execution})
			log := result.Files["output.log"]
			if err != nil || result.Status != compilejobs.StatusSuccess {
				t.Fatalf("TeX Live %s returned %q: %v\n%s", profile.year, result.Status, err, log)
			}
			if !bytes.Contains(log, []byte("TeX Live "+profile.year)) || !bytes.Contains(log, []byte("Fandol")) {
				t.Fatalf("the observed compiler or CJK font differs from the selected profile\n%s", log)
			}
			if !bytes.HasPrefix(result.Files["output.pdf"], []byte("%PDF-")) || !bytes.Contains(result.Files["output.bbl"], []byte("Knuth")) {
				t.Fatal("missing PDF or compiled bibliography")
			}
			mapping := result.Files["output.synctex.gz"]
			source := "chapters/intro.tex"
			forward, err := executor.SyncTeX(t.Context(), compilejobs.SyncQuery{File: source, Line: 1, Column: 1, Execution: execution}, mapping)
			if err != nil || len(forward.PDF) == 0 {
				t.Fatalf("source-to-PDF SyncTeX returned %+v: %v", forward, err)
			}
			point := forward.PDF[0]
			reverse, err := executor.SyncTeX(t.Context(), compilejobs.SyncQuery{Page: point.Page, H: point.H, V: point.V, Execution: execution}, mapping)
			if err != nil || !slices.ContainsFunc(reverse.Code, func(position compilejobs.CodePosition) bool { return position.File == source }) {
				t.Fatalf("PDF-to-source SyncTeX returned %+v: %v", reverse, err)
			}
		})
	}
}
