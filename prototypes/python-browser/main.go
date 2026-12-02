// This probe runs only the embedded synthetic fixtures in an isolated browser.
package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/chromedp/chromedp"
)

//go:embed index.html launch.js worker.js sample.py
var fixtures embed.FS

type result struct {
	Value  string   `json:"value"`
	Stdout []string `json:"stdout"`
	Output string   `json:"output"`
	Error  string   `json:"error,omitempty"`
}

func main() {
	assets := flag.String("assets", "", "directory containing the verified Pyodide runtime and fixture wheels")
	browser := flag.String("browser", "", "path to the Chromium executable")
	gvisor := flag.Bool("inside-gvisor", false, "use gVisor as the outer sandbox when Chromium cannot nest its sandbox")
	verbose := flag.Bool("verbose", false, "log fixture requests and Chromium startup diagnostics")
	timeout := flag.Duration("timeout", 45*time.Second, "maximum test duration")
	flag.Parse()
	if *assets == "" {
		log.Fatal("-assets is required")
	}
	if err := run(*assets, *browser, *gvisor, *verbose, *timeout); err != nil {
		log.Fatal(err)
	}
}

func run(assets, browser string, gvisor, verbose bool, timeout time.Duration) error {
	server := httptest.NewServer(fixtureHandler(assets, verbose))
	defer server.Close()
	options := slices.Clone(chromedp.DefaultExecAllocatorOptions[:])
	if browser != "" {
		options = append(options, chromedp.ExecPath(browser))
	}
	if gvisor {
		options = append(options, chromedp.NoSandbox)
	}
	if verbose {
		options = append(options, chromedp.CombinedOutput(os.Stderr))
	}
	allocator, stop := chromedp.NewExecAllocator(context.Background(), options...)
	defer stop()
	tab, closeTab := chromedp.NewContext(allocator)
	defer closeTab()
	ctx, cancel := context.WithTimeout(tab, timeout)
	defer cancel()
	if err := chromedp.Do(ctx, chromedp.Navigate(server.URL)); err != nil {
		return fmt.Errorf("open Pyodide fixture: %w", err)
	}
	got, err := chromedp.Run(ctx, chromedp.Evaluate[result]("globalThis.probe", chromedp.EvalAwaitPromise))
	if err != nil {
		return fmt.Errorf("run Pyodide worker: %w", err)
	}
	if got.Error != "" {
		return errors.New(got.Error)
	}
	if got.Value != "true" || !slices.Contains(got.Stdout, "worker-host: ok") || got.Output != "asset from Go\n" {
		return fmt.Errorf("unexpected worker output: %+v", got)
	}
	return json.NewEncoder(os.Stdout).Encode(got)
}

func fixtureHandler(assets string, verbose bool) http.Handler {
	files := map[string]string{
		"/":          "index.html",
		"/launch.js": "launch.js",
		"/worker.js": "worker.js",
		"/sample.py": "sample.py",
	}
	allowedAssets := []string{
		"pyodide.mjs", "pyodide.asm.js", "pyodide.asm.wasm", "pyodide-lock.json", "python_stdlib.zip",
		"tomli-2.2.1-py3-none-any.whl", "xxhash-3.5.0-cp313-cp313-pyodide_2025_0_wasm32.whl",
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if verbose {
			log.Print(r.URL.Path)
		}
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self' 'unsafe-eval'; worker-src 'self'; connect-src 'self'")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		if r.URL.Path == "/fixture.json" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"text":"asset from Go"}`))
			return
		}
		if name, ok := files[r.URL.Path]; ok {
			http.ServeFileFS(w, r, fixtures, name)
			return
		}
		if asset, ok := strings.CutPrefix(r.URL.Path, "/runtime/"); ok && slices.Contains(allowedAssets, asset) {
			http.ServeFile(w, r, filepath.Join(assets, asset))
			return
		}
		http.NotFound(w, r)
	})
}
