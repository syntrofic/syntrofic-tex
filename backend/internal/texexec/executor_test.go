package texexec

import (
	"archive/tar"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestStageKeepsRelativeProjectPaths(t *testing.T) {
	project := projects.Snapshot{
		RootDocumentPath: "article/main.tex",
		Files: []projects.SnapshotFile{
			{Path: "article/main.tex", Content: []byte("正文")},
			{Path: "references.bib", Content: []byte("references")},
		},
	}
	directory, err := stage(project)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	for _, file := range project.Files {
		content, err := os.ReadFile(filepath.Join(directory, "input", file.Path))
		if err != nil || !bytes.Equal(content, file.Content) {
			t.Fatalf("snapshot file %q: %v", file.Path, err)
		}
	}
	project.Files = append(project.Files, projects.SnapshotFile{Path: "../outside.tex"})
	if directory, err := stage(project); directory != "" || err == nil {
		t.Fatal("unexpected acceptance of a non-project path")
	}
}

func TestReadResultUsesUpstreamOutputs(t *testing.T) {
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	for _, entry := range []struct{ name, content string }{
		{"status", "success\n"},
		{"output.pdf", "%PDF-1.7\n"},
		{"output.log", "finished\n"},
	} {
		if err := writer.WriteHeader(&tar.Header{Name: entry.name, Size: int64(len(entry.content)), Mode: 0644}); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write([]byte(entry.content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	result, err := readResult(archive.Bytes())
	if err != nil || result.Status != compilejobs.StatusSuccess || len(result.Files) != 2 {
		t.Fatalf("compile result: %+v, %v", result, err)
	}

	var extended bytes.Buffer
	extWriter := tar.NewWriter(&extended)
	for _, name := range []string{"status", "output.pdf", "output.idx", "output.gls", "output.bcf", "output.fls", "output.toc", "output.nav"} {
		body := "ok\n"
		switch name {
		case "status":
			body = "success\n"
		case "output.pdf":
			body = "%PDF-1.7\n"
		}
		if err := extWriter.WriteHeader(&tar.Header{Name: name, Size: int64(len(body)), Mode: 0644}); err != nil {
			t.Fatal(err)
		}
		if _, err := extWriter.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	_ = extWriter.Close()
	extResult, err := readResult(extended.Bytes())
	if err != nil {
		t.Fatalf("extended compile artifacts rejected: %v", err)
	}
	for _, wantPublic := range []string{"output.idx", "output.gls", "output.bcf", "output.fls", "output.toc"} {
		if _, ok := extResult.Files[wantPublic]; !ok {
			t.Fatalf("missing public artifact %s", wantPublic)
		}
	}
	if _, ok := extResult.AuxiliaryFiles["output.nav"]; !ok {
		t.Fatal("missing warm auxiliary output.nav")
	}

	var rejected bytes.Buffer
	rejWriter := tar.NewWriter(&rejected)
	for _, name := range []string{"status", "output.sh"} {
		body := "x\n"
		_ = rejWriter.WriteHeader(&tar.Header{Name: name, Size: int64(len(body)), Mode: 0644})
		_, _ = rejWriter.Write([]byte(body))
	}
	_ = rejWriter.Close()
	if _, err := readResult(rejected.Bytes()); err == nil {
		t.Fatal("expected unexpected compile artifact output.sh to be rejected")
	}
}

func TestPinnedSandboxCompiler(t *testing.T) {
	socket := os.Getenv("SYNTROFIC_TEX_TEST_DOCKER_SOCKET")
	if socket == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_DOCKER_SOCKET on a local Linux gVisor host")
	}
	executor, err := New(socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = executor.Close(context.Background()) })
	if err := executor.Check(t.Context()); err != nil {
		t.Fatal(err)
	}

	project := projects.Snapshot{
		RootDocumentPath: "paper.tex",
		Compiler:         "xelatex",
		Files: []projects.SnapshotFile{
			{Path: "paper.tex", Content: []byte(`\documentclass[UTF8,fontset=fandol]{ctexart}
\begin{document}
中文论文与参考文献 \cite{knuth}.
\bibliographystyle{plain}
\bibliography{references}
\end{document}
`)},
			{Path: "references.bib", Content: []byte(`@book{knuth, author={Donald E. Knuth}, title={The TeXbook}, year={1984}, publisher={Addison-Wesley}}`)},
		},
	}
	for _, tc := range []struct {
		name  string
		draft bool
	}{
		{name: "normal"},
		{name: "draft", draft: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			result, err := executor.Compile(ctx, compilejobs.Input{Snapshot: project, Draft: tc.draft, StopOnFirstError: true, FileLineErrors: true})
			if err != nil {
				t.Fatal(err)
			}
			if result.Status != compilejobs.StatusSuccess {
				t.Fatalf("TeX status %q; log: %s", result.Status, result.Files["output.log"])
			}
			for _, name := range []string{"output.pdf", "output.log", "output.synctex.gz", "output.bbl"} {
				if len(result.Files[name]) == 0 {
					t.Errorf("missing artifact %q", name)
				}
			}
			if !bytes.Contains(result.Files["output.log"], []byte("Fandol")) {
				t.Error("LaTeX log did not show the CJK font")
			}
		})
	}

	t.Run("nested-source", func(t *testing.T) {
		project := projects.Snapshot{RootDocumentPath: "article/main.tex", Compiler: "pdflatex",
			Files: []projects.SnapshotFile{
				{Path: "article/main.tex", Content: []byte("\\documentclass{article}\n\\begin{document}\n\\input{article/chapter.tex}\n\\end{document}\n")},
				{Path: "article/chapter.tex", Content: []byte("First paragraph.\n\nSecond paragraph.\n")},
			},
		}
		result, err := executor.Compile(t.Context(), compilejobs.Input{Snapshot: project})
		if err != nil || result.Status != compilejobs.StatusSuccess {
			t.Fatalf("nested compile status %s: %v\n%s", result.Status, err, result.Files["output.log"])
		}
		artifact := result.Files["output.synctex.gz"]
		forward, err := executor.SyncTeX(t.Context(), compilejobs.SyncQuery{File: "article/chapter.tex", Line: 3, Column: 1}, artifact)
		if err != nil || len(forward.PDF) == 0 {
			t.Fatalf("nested source to PDF: %+v, %v", forward, err)
		}
		point := forward.PDF[0]
		reverse, err := executor.SyncTeX(t.Context(), compilejobs.SyncQuery{Page: point.Page, H: point.H, V: point.V}, artifact)
		if err != nil || len(reverse.Code) == 0 || reverse.Code[0].File != "article/chapter.tex" || reverse.Code[0].Line != 3 {
			t.Fatalf("PDF to nested source: %+v, %v", reverse, err)
		}
		count, err := executor.WordCount(t.Context(), project)
		if err != nil || count.TextWords != 4 || count.Errors != 0 {
			t.Fatalf("word count with included nested file: %+v, %v", count, err)
		}
	})

	t.Run("captured-timeout", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		project := projects.Snapshot{RootDocumentPath: "main.tex", Compiler: "pdflatex", Files: []projects.SnapshotFile{
			{Path: "main.tex", Content: []byte(`\documentclass{article}
\begin{document}
\loop\iftrue\repeat
\end{document}`)},
		}}
		result, err := executor.Compile(ctx, compilejobs.Input{Snapshot: project, TimeoutSeconds: 2})
		if err != nil || result.Status != compilejobs.StatusTimedOut {
			t.Fatalf("captured TeX timeout returned %q, %v", result.Status, err)
		}
	})
}

func TestPinnedSandboxUsesPriorAuxiliaries(t *testing.T) {
	socket := os.Getenv("SYNTROFIC_TEX_TEST_DOCKER_SOCKET")
	if socket == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_DOCKER_SOCKET on a local Linux gVisor host")
	}
	executor, err := New(socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = executor.Close(context.Background()) })
	input := compilejobs.Input{StopOnFirstError: true, Snapshot: projects.Snapshot{
		RootDocumentPath: "main.tex", Compiler: "pdflatex",
		Files: []projects.SnapshotFile{{Path: "main.tex", Content: []byte(`\documentclass{article}
\makeatletter
\AtEndDocument{\immediate\write\@auxout{\string\gdef\string\PriorCompileMarker{yes}}}
\makeatother
\begin{document}
First revision.
\end{document}
`)}},
	}}
	first, err := executor.Compile(t.Context(), input)
	if err != nil || first.Status != compilejobs.StatusSuccess ||
		!bytes.Contains(first.AuxiliaryFiles["output.aux"], []byte("PriorCompileMarker")) {
		t.Fatalf("initial compile did not generate auxiliary state: %v (%s)\n%s", err, first.Status, first.Files["output.log"])
	}
	input.Snapshot.Files[0].Content = bytes.Replace(input.Snapshot.Files[0].Content, []byte("First revision."),
		[]byte("\\ifdefined\\PriorCompileMarker Second revision.\\else\\errmessage{missing auxiliary state}\\fi"), 1)
	cold, err := executor.Compile(t.Context(), input)
	if err != nil || cold.Status != compilejobs.StatusStoppedOnFirstError ||
		!bytes.Contains(cold.Files["output.log"], []byte("missing auxiliary state")) {
		t.Fatalf("cold build did not exercise the marker: %v (%s)\n%s", err, cold.Status, cold.Files["output.log"])
	}
	input.AuxiliaryFiles = first.AuxiliaryFiles
	warm, err := executor.Compile(t.Context(), input)
	if err != nil || warm.Status != compilejobs.StatusSuccess {
		t.Fatalf("revised source could not use the previous auxiliary: %v (%s)\n%s", err, warm.Status, warm.Files["output.log"])
	}

	// Sticky session 1-pass incremental fast-path test on a named ProjectID.
	stickySnap := projects.Snapshot{
		ProjectID:        "sticky-integration-test",
		RootDocumentPath: "main.tex",
		Compiler:         "pdflatex",
		Files: []projects.SnapshotFile{{
			Path:    "main.tex",
			Content: []byte("\\documentclass{article}\n\\usepackage{amsmath}\n\\begin{document}\nSticky compile v1: $x=1$.\n\\end{document}\n"),
		}},
	}
	s1, err := executor.Compile(t.Context(), compilejobs.Input{
		UserID:       "user-a",
		AuxiliaryKey: "k1",
		Snapshot:     stickySnap,
	})
	if err != nil || s1.Status != compilejobs.StatusSuccess || len(s1.AuxiliaryFiles) == 0 {
		t.Fatalf("sticky build 1 failed: %v (%s)", err, s1.Status)
	}
	stickySnap.Files[0].Content = []byte("\\documentclass{article}\n\\usepackage{amsmath}\n\\begin{document}\nSticky compile v2: $x=2$.\n\\end{document}\n")
	t0 := time.Now()
	s2, err := executor.Compile(t.Context(), compilejobs.Input{
		UserID:         "user-a",
		AuxiliaryKey:   "k1",
		Snapshot:       stickySnap,
		AuxiliaryFiles: s1.AuxiliaryFiles,
	})
	s2Elapsed := time.Since(t0)
	if err != nil || s2.Status != compilejobs.StatusSuccess || !bytes.HasPrefix(s2.Files["output.pdf"], []byte("%PDF-")) {
		t.Fatalf("sticky build 2 failed: %v (%s)\n%s", err, s2.Status, s2.Files["output.log"])
	}
	t.Logf("sticky real-gVisor incremental compile #2 took %dms", s2Elapsed.Milliseconds())
	if s2Elapsed > 2500*time.Millisecond {
		t.Fatalf("sticky build 2 unexpectedly slow: %v", s2Elapsed)
	}
}
