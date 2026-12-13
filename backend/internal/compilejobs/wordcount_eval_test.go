package compilejobs

import (
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestEvalWordCountComprehensive(t *testing.T) {
	t.Run("mainbasic", func(t *testing.T) {
		snap := projects.Snapshot{
			RootDocumentPath: "main.tex",
			Files: []projects.SnapshotFile{{
				Path: "main.tex",
				Kind: "doc",
				Content: []byte(`\documentclass{article}
\usepackage{graphicx} % Required for inserting images
\title{Go backed upstream project}
\author{Ada Lovelace}
\date{December 2026}
\begin{document}
\maketitle
\section{Introduction}
\end{document}`),
			}},
		}
		got, err := EvalWordCount(snap)
		if err != nil {
			t.Fatal(err)
		}
		if got.Encoding != "utf8" || got.Headers != 2 || got.HeadWords != 5 || got.TextWords != 0 || got.Errors != 0 {
			t.Fatalf("unexpected mainbasic count: %+v", got)
		}
	})

	t.Run("example-like-floats-math-cjk", func(t *testing.T) {
		snap := projects.Snapshot{
			RootDocumentPath: "main.tex",
			Files: []projects.SnapshotFile{{
				Path: "main.tex",
				Kind: "doc",
				Content: []byte(`\documentclass{article}
\usepackage[english]{babel}
\title{My Paper}
\author{You}
% \begin{document} commented fake start
\begin{document}
\section{Introduction}
Hello world! % ignore commented words
Testing $a+b=c$ and \(x^2\) plus \$100.
\[ E = mc^2 \]
\begin{equation}
F = ma
\end{equation}
\begin{figure}
\includegraphics[width=0.5\linewidth]{frog.jpg}
\caption{\label{fig:1}A frog caption.}
\end{figure}
\begin{table}
\begin{tabular}{l|r}
Item & Count \\
\end{tabular}
\caption{Table caption.}
\end{table}
\footnote{Note words.}
\href{https://example.com}{Clickable link} and \textbf{bold}.
\begin{verbatim}
not counted verbatim words
\end{verbatim}
\verb|also skipped|
中文测试
\end{document}`),
			}},
		}
		got, err := EvalWordCount(snap)
		if err != nil {
			t.Fatal(err)
		}
		// Title (2) + Section (1) => Headers: 2, HeadWords: 3
		// Elements: 2 (figure + table)
		// Outside: "A frog caption." (3) + "Table caption." (2) + "Note words." (2) = 7
		// MathInline: 2, MathDisplay: 2
		// Text: Hello(1) world(2) Testing(3) and(4) plus(5) 100(6) Clickable(7) link(8) and(9) bold(10) 中(11) 文(12) 测(13) 试(14)
		if got.Headers != 2 || got.HeadWords != 3 || got.Elements != 2 || got.Outside != 7 ||
			got.MathInline != 2 || got.MathDisplay != 2 || got.TextWords != 14 || got.Errors != 0 {
			t.Fatalf("unexpected comprehensive count: %+v", got)
		}
	})

	t.Run("includes-missing-and-cycle", func(t *testing.T) {
		snap := projects.Snapshot{
			RootDocumentPath: "chapters/main.tex",
			Files: []projects.SnapshotFile{
				{Path: "chapters/main.tex", Kind: "doc", Content: []byte(`\begin{document}
\input{chapters/part1.tex}
\include{part2}
\input{missing.tex}
\end{document}`)},
				{Path: "chapters/part1.tex", Kind: "doc", Content: []byte(`Two words. \input{chapters/main.tex}`)},
				{Path: "chapters/part2.tex", Kind: "doc", Content: []byte(`Three more words.`)},
			},
		}
		got, err := EvalWordCount(snap)
		if err != nil {
			t.Fatal(err)
		}
		if got.TextWords != 5 || got.Errors != 2 || !strings.Contains(got.Messages, "missing.tex") {
			t.Fatalf("unexpected include/error count: %+v", got)
		}
	})
}
