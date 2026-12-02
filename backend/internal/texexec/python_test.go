package texexec

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

//go:embed python-compat/smoke.py
var compatiblePythonSmoke string

func TestCompatiblePythonImage(t *testing.T) {
	socket, image := os.Getenv("SYNTROFIC_TEX_TEST_DOCKER_SOCKET"), os.Getenv("SYNTROFIC_TEX_TEST_PYTHON_COMPAT_IMAGE")
	if socket == "" || image == "" {
		t.Skip("set the local gVisor Docker socket and the immutable compatibility image")
	}
	executor, err := New(socket)
	if err != nil {
		t.Fatal(err)
	}
	if err := executor.CheckPython(t.Context(), image); err != nil {
		t.Fatal(err)
	}
	input := compilejobs.PythonInput{Script: "smoke.py", Snapshot: projects.Snapshot{Files: []projects.SnapshotFile{
		{Path: "smoke.py", Kind: "doc", Content: []byte(compatiblePythonSmoke)},
	}}}
	var output []compilejobs.PythonLine
	result, err := executor.RunPython(t.Context(), input, func(line compilejobs.PythonLine) error {
		output = append(output, line)
		return nil
	})
	if err != nil || result.Status != compilejobs.StatusSuccess {
		t.Fatalf("native packages failed in gVisor: status=%q error=%v log=%+v", result.Status, err, output)
	}
}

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
	for _, test := range []struct {
		name, source, value string
	}{
		{"boolean", "True", "true"},
		{"integer-valued float", "1.0", "1"},
		{"decimal threshold", "1e-6", "0.000001"},
		{"scientific notation", "1e-7", "1e-7"},
		{"positive infinity", `float("inf")`, "Infinity"},
		{"signed zero", "-0.0", "0"},
		{"integer subclass", "class Value(int):\n    def __str__(self): return 'custom'\nValue(7)", "7"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var lines []compilejobs.PythonLine
			result, err := executor.RunPython(t.Context(), input("print(True)\n"+test.source), func(line compilejobs.PythonLine) error {
				lines = append(lines, line)
				return nil
			})
			if err != nil || result.Status != compilejobs.StatusSuccess || len(lines) != 2 ||
				lines[0].Line != "True" || lines[1].Line != test.value {
				t.Fatalf("unexpected scalar rendering: status=%q error=%v lines=%+v", result.Status, err, lines)
			}
		})
	}
	t.Run("bounded tail and final error", func(t *testing.T) {
		var lines []compilejobs.PythonLine
		result, err := executor.RunPython(t.Context(), input(`
import atexit
import sys
def cleanup():
    print("cleanup diagnostic", file=sys.stderr)
    for index in range(6000):
        print("exit output", index)
atexit.register(cleanup)
for index in range(6000):
    print("before failure", index, "x" * 128)
raise ValueError("final exception survives output flood")
`), func(line compilejobs.PythonLine) error {
			lines = append(lines, line)
			return nil
		})
		if err != nil || result.Status != compilejobs.StatusFailure || len(lines) > 5000 || len(lines) < 100 {
			t.Fatalf("unexpected log status=%q lines=%d error=%v", result.Status, len(lines), err)
		}
		total := 0
		for _, event := range lines {
			total += len(event.Line) + 1
		}
		if total > 1<<20 || lines[0].Stream != "stdout" || !strings.HasPrefix(lines[0].Line, "before failure 0 ") ||
			!slices.Contains(lines[len(lines)-100:], compilejobs.PythonLine{Stream: "stdout", Line: "exit output 5999"}) ||
			!slices.Contains(lines[len(lines)-100:], compilejobs.PythonLine{Stream: "stderr", Line: "ValueError: final exception survives output flood"}) {
			t.Fatalf("missing late output or error: bytes=%d final=%+v", total, lines[len(lines)-4:])
		}
	})
	t.Run("same-byte rewrite", func(t *testing.T) {
		result, err := executor.RunPython(t.Context(), input(`
from pathlib import Path
Path("existing.txt").write_bytes(b"old")
`), nil)
		if err != nil || result.Status != compilejobs.StatusSuccess || len(result.Files) != 1 ||
			result.Files[0].Path != "existing.txt" || string(result.Files[0].Content) != "old" {
			t.Fatalf("same-byte rewrite did not appear as a generated file: %+v (%v)", result, err)
		}
	})
	// This subtest locks the product editor Run path to server CPython.
	// js, pyodide.ffi, pyodide.http, and micropip stay on the upstream worker
	// and prototypes/python-browser. PLAN.md lists the Chromium executor checklist.
	t.Run("browser modules unavailable", func(t *testing.T) {
		var lines []compilejobs.PythonLine
		result, err := executor.RunPython(t.Context(), input(`
import importlib
import sys
for name in ("js", "pyodide.ffi", "pyodide.http", "micropip"):
    try:
        importlib.import_module(name)
    except ModuleNotFoundError as error:
        print(f"{name} {type(error).__name__}", file=sys.stderr)
    else:
        raise RuntimeError(name)
raise ModuleNotFoundError("js")
`), func(line compilejobs.PythonLine) error {
			lines = append(lines, line)
			return nil
		})
		if err != nil || result.Status != compilejobs.StatusFailure || result.ErrorType != "ModuleNotFoundError" {
			t.Fatalf("browser modules were available: status=%q errorType=%q error=%v lines=%+v", result.Status, result.ErrorType, err, lines)
		}
		for _, name := range []string{"js", "pyodide.ffi", "pyodide.http", "micropip"} {
			if !slices.Contains(lines, compilejobs.PythonLine{Stream: "stderr", Line: name + " ModuleNotFoundError"}) {
				t.Fatalf("missing %s failure in %+v", name, lines)
			}
		}
		if !slices.Contains(lines, compilejobs.PythonLine{Stream: "stderr", Line: "Only packages in this Python runtime are available. Runtime package installation is unavailable."}) {
			t.Fatalf("missing package hint in %+v", lines)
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
