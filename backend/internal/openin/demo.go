package openin

import (
	"encoding/base64"
	"sync"
)

// DemoArchive contains the original three-file example embedded on /devs.
var DemoArchive = sync.OnceValues(func() (string, error) {
	archive, err := buildZIP([]projectFile{
		{"main.tex", []byte(`\documentclass{article}
\usepackage{subfiles}
\title{I am a Zip file}
\author{Overleaf}
\date{June 2023}
\begin{document}
\maketitle
\section{Introduction}
\subfile{main2}
\subsection{How to add Citations and a References List}
Citation example: \cite{greenwade93}
\bibliographystyle{alpha}
\bibliography{sample}
\end{document}
`)},
		{"sample.bib", []byte(`@article{greenwade93,
    author  = "George D. Greenwade",
    title   = "The {C}omprehensive {T}ex {A}rchive {N}etwork ({CTAN})",
    year    = "1993",
    journal = "TUGBoat",
    volume  = "14",
    number  = "3",
    pages   = "342--351"
}
`)},
		{"main2.tex", []byte(`\documentclass[./main.tex]{subfiles}
\begin{document}
\textbf{Hello from another file!}
\end{document}
`)},
	})
	return base64.StdEncoding.EncodeToString(archive), err
})
