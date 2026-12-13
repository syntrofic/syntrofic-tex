package compilejobs

import (
	"bytes"
	"compress/gzip"
	"math"
	"strings"
	"testing"
)

func TestEvalSyncTeXForwardAndReverse(t *testing.T) {
	// Valid SyncTeX v1 snippet containing system TeX Live paths (to be ignored),
	// nested project paths (/work/project/./article/main.tex and chapter.tex),
	// '=' coordinate shorthand for lastV, and both hbox ('(') and leaf ('h') nodes.
	raw := strings.Join([]string{
		"SyncTeX Version:1",
		"Input:1:/usr/local/texlive/2025/texmf-dist/tex/latex/base/article.cls",
		"Input:2:/work/project/./article/main.tex",
		"Input:3:/work/project/article/chapter.tex",
		"Output:pdf",
		"Magnification:1000",
		"Unit:1",
		"X Offset:0",
		"Y Offset:0",
		"Content:",
		"!100",
		"{1",
		"(1,10:4736286,6553600:20000000,786432,0",
		"(3,2:4736286,7864320:15000000,655360,131072",
		"h3,3:5000000,=:9000000,655360,131072",
		")",
		"(3,5:4736286,9175040:12000000,655360,0",
		"h3,6:5200000,=:8000000,655360,0",
		")",
		")",
		"}1",
		"Postamble:",
		"",
	}, "\n")

	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	if _, err := gz.Write([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	for name, payload := range map[string][]byte{
		"raw":  []byte(raw),
		"gzip": gzBuf.Bytes(),
	} {
		t.Run(name, func(t *testing.T) {
			forward, err := EvalSyncTeX(payload, SyncQuery{File: "article/chapter.tex", Line: 3, Column: 1})
			if err != nil {
				t.Fatalf("forward EvalSyncTeX: %v", err)
			}
			if len(forward.PDF) == 0 {
				t.Fatal("expected at least one PDF position")
			}
			pos := forward.PDF[0]
			if pos.Page != 1 || pos.H <= 0 || pos.V <= 0 || pos.Width <= 0 || pos.Height <= 0 {
				t.Fatalf("unexpected forward PDF position: %+v", pos)
			}
			// Verify SyncTeX scaling conversion: 4736286 sp ~ 72.00 bp.
			if math.Abs(pos.H-72.0) > 0.5 {
				t.Fatalf("expected H near 72bp, got %f", pos.H)
			}

			reverse, err := EvalSyncTeX(payload, SyncQuery{Page: 1, H: pos.H + 5, V: pos.V - 1})
			if err != nil {
				t.Fatalf("reverse EvalSyncTeX: %v", err)
			}
			if len(reverse.Code) == 0 || reverse.Code[0].File != "article/chapter.tex" || reverse.Code[0].Line != 3 {
				t.Fatalf("unexpected reverse code position: %+v", reverse)
			}

			// System TeX Live class files must not be exposed as project files.
			sysForward, err := EvalSyncTeX(payload, SyncQuery{File: "usr/local/texlive/2025/texmf-dist/tex/latex/base/article.cls", Line: 10})
			if err != nil || len(sysForward.PDF) != 0 {
				t.Fatalf("expected system file lookup to return empty, got (%+v, %v)", sysForward, err)
			}
		})
	}
}

func TestEvalSyncTeXRejectsInvalidInputs(t *testing.T) {
	if _, err := EvalSyncTeX(nil, SyncQuery{File: "main.tex", Line: 1}); err == nil {
		t.Fatal("expected empty SyncTeX data to fail")
	}
	sample := []byte("SyncTeX Version:1\nContent:\n")
	if _, err := EvalSyncTeX(sample, SyncQuery{File: "../secret.tex", Line: 1}); err == nil {
		t.Fatal("expected path traversal query to fail")
	}
	if _, err := EvalSyncTeX(sample, SyncQuery{Page: 0, H: 10, V: 10}); err == nil {
		t.Fatal("expected invalid page 0 to fail")
	}
	if _, err := EvalSyncTeX(sample, SyncQuery{Page: 1, H: math.NaN(), V: 10}); err == nil {
		t.Fatal("expected NaN coordinate to fail")
	}
}
