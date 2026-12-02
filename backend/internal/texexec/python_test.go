package texexec

import (
	"bytes"
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestPinnedPythonRunner(t *testing.T) {
	socket := os.Getenv("SYNTROFIC_TEX_TEST_DOCKER_SOCKET")
	if socket == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_DOCKER_SOCKET to a local runsc Docker socket")
	}
	executor, err := New(socket)
	if err != nil {
		t.Fatal(err)
	}
	if err := executor.CheckPython(t.Context(), os.Getenv("SYNTROFIC_TEX_TEST_PYTHON_IMAGE")); err != nil {
		t.Fatal(err)
	}
	input := func(body string) compilejobs.PythonInput {
		return compilejobs.PythonInput{
			Script: "main.py",
			Snapshot: projects.Snapshot{
				Files: []projects.SnapshotFile{
					{Path: "main.py", Kind: "doc", Content: []byte(body)},
					{Path: "helper.py", Kind: "doc", Content: []byte("operand = 20\n")},
					{Path: "existing.txt", Kind: "doc", Content: []byte("old")},
				},
			},
		}
	}
	t.Run("imports streaming and outputs", func(t *testing.T) {
		begin := time.Now()
		var lines []compilejobs.PythonLine
		var first time.Duration
		result, err := executor.RunPython(t.Context(), input(`
import asyncio
import sys
import helper
import numpy as np
from pathlib import Path
print("开始运行")
print("stderr fixture", file=sys.stderr)
pending = asyncio.create_task(asyncio.sleep(0.6, result=42))
await asyncio.sleep(0)
Path("figures").mkdir()
Path("figures/output.txt").write_text(str(np.array([helper.operand, 22]).sum()))
Path("existing.txt").write_text("updated")
Path("temporary.txt").write_text("remove")
Path("temporary.txt").unlink()
await pending
`), func(event compilejobs.PythonLine) error {
			if len(lines) == 0 {
				first = time.Since(begin)
			}
			lines = append(lines, event)
			return nil
		})
		if err != nil || result.Status != compilejobs.StatusSuccess {
			t.Fatalf("run status %+v, output %+v, error %v", result, lines, err)
		}
		if first <= 0 || time.Since(begin)-first < 400*time.Millisecond {
			t.Fatalf("stdout was not emitted before completion: %v", first)
		}
		for _, wanted := range []compilejobs.PythonLine{
			{Stream: "stdout", Line: "开始运行"},
			{Stream: "stderr", Line: "stderr fixture"},
			{Stream: "stdout", Line: "42"},
		} {
			if !slices.Contains(lines, wanted) {
				t.Fatalf("missing output line %+v in %+v", wanted, lines)
			}
		}
		if !slices.Contains(result.Imports, "helper.py") {
			t.Fatalf("local module read was missing: %v", result.Imports)
		}
		if len(result.Files) != 2 || result.Files[0].Path != "existing.txt" ||
			string(result.Files[0].Content) != "updated" ||
			result.Files[1].Path != "figures/output.txt" || string(result.Files[1].Content) != "42" {
			t.Fatalf("unexpected generated files: %+v", result.Files)
		}
	})
	t.Run("stops running Python", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result, err := executor.RunPython(ctx, input("import time\nprint('running')\ntime.sleep(20)\n"), func(line compilejobs.PythonLine) error {
			if line.Line == "running" {
				cancel()
			}
			return nil
		})
		if !errors.Is(err, context.Canceled) || len(result.Files) != 0 {
			t.Fatalf("Python was not interrupted: %+v, %v", result, err)
		}
	})
	if executor.pythonImage == PythonImage {
		t.Run("scientific plotting", func(t *testing.T) {
			result, err := executor.RunPython(t.Context(), input(`
import matplotlib.pyplot as plt
import pandas as pd
import scipy
import sympy as sp
x = sp.Symbol("x")
data = pd.Series([sp.diff(x**2, x).subs(x, i) for i in range(4)])
plt.plot(data)
plt.savefig("chart.png")
`), nil)
			if err != nil || result.Status != compilejobs.StatusSuccess || len(result.Files) != 1 ||
				result.Files[0].Path != "chart.png" || !bytes.HasPrefix(result.Files[0].Content, []byte("\x89PNG\r\n\x1a\n")) {
				t.Fatalf("scientific run did not produce PNG: status=%q files=%d, %v", result.Status, len(result.Files), err)
			}
		})
	}
}
