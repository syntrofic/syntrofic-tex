package texexec

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestDockerAPISocketStreamingAndWarmPool(t *testing.T) {
	t.Setenv("SYNTROFIC_TEX_WARM_POOL_SIZE", "1")
	t.Setenv("SYNTROFIC_TEX_DISABLE_FONT_CACHE", "true")

	// Keep socket path short for macOS 104-char sun_path limit.
	sockFile, err := os.CreateTemp("", "texsock-*.sock")
	if err != nil {
		t.Fatal(err)
	}
	sockPath := sockFile.Name()
	_ = sockFile.Close()
	_ = os.Remove(sockPath)
	t.Cleanup(func() { _ = os.Remove(sockPath) })

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var mu sync.Mutex
	seq := 0
	running := make(map[string]bool)
	stdinSeen := make(map[string][]string)
	var attachCalls, createCalls atomic.Int32

	writeFrame := func(w io.Writer, streamType byte, payload []byte) {
		var hdr [8]byte
		hdr[0] = streamType
		binary.BigEndian.PutUint32(hdr[4:8], uint32(len(payload)))
		_, _ = w.Write(hdr[:])
		_, _ = w.Write(payload)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /info", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"OSType":      "linux",
			"Runtimes":    map[string]any{"runsc": map[string]any{}},
			"MemoryLimit": true,
			"SwapLimit":   true,
			"CpuCfsQuota": true,
			"PidsLimit":   true,
		})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/images/") && strings.HasSuffix(path, "/json"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"Id":"sha256:mock"}`))
		case r.Method == http.MethodPost && path == "/containers/create":
			createCalls.Add(1)
			mu.Lock()
			seq++
			id := fmt.Sprintf("mock-%d", seq)
			running[id] = false
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{"Id": id})
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/json"):
			id := strings.TrimSuffix(strings.TrimPrefix(path, "/containers/"), "/json")
			mu.Lock()
			isRun := running[id]
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"State": map[string]bool{"Running": isRun}})
		case r.Method == http.MethodPost && strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/start"):
			id := strings.TrimSuffix(strings.TrimPrefix(path, "/containers/"), "/start")
			mu.Lock()
			running[id] = true
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/wait"):
			_ = json.NewEncoder(w).Encode(map[string]int{"StatusCode": 0})
		case r.Method == http.MethodDelete && strings.HasPrefix(path, "/containers/"):
			id := strings.TrimPrefix(path, "/containers/")
			mu.Lock()
			delete(running, id)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/attach"):
			attachCalls.Add(1)
			id := strings.TrimSuffix(strings.TrimPrefix(path, "/containers/"), "/attach")
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijack", http.StatusInternalServerError)
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
			_ = rw.Flush()

			// Read streamed stdin TAR entries until EOF.
			var entries []string
			tr := tar.NewReader(bufio.NewReader(rw.Reader))
			for {
				hdr, err := tr.Next()
				if err != nil {
					break
				}
				entries = append(entries, hdr.Name)
				_, _ = io.Copy(io.Discard, tr)
			}
			mu.Lock()
			stdinSeen[id] = entries
			mu.Unlock()

			outTar := buildTar(t, []struct {
				name string
				body []byte
				flag byte
			}{
				{name: "status", body: []byte("success\n")},
				{name: "output.pdf", body: []byte("%PDF-1.7 mock\n")},
				{name: "output.log", body: []byte("mock log\n")},
			})
			writeFrame(conn, 1, outTar)
		default:
			http.NotFound(w, r)
		}
	})

	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	exec, err := New(sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exec.Close(context.Background()) })

	if !exec.StreamsSnapshotImages() {
		t.Fatal("expected Executor.StreamsSnapshotImages to return true")
	}
	if err := exec.Check(t.Context()); err != nil {
		t.Fatalf("Check failed against mock Docker socket: %v", err)
	}

	// Allow background standby container warmup from Check() to finish.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		exec.pool.mu.Lock()
		warmReady := exec.pool.idle != nil
		exec.pool.mu.Unlock()
		if warmReady {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	var imageResolved atomic.Bool
	snap := projects.Snapshot{
		ProjectID:        "proj-1",
		RootDocumentPath: "main.tex",
		Compiler:         "pdflatex",
		Files: []projects.SnapshotFile{
			{Path: "main.tex", Content: []byte(`\documentclass{article}\begin{document}hi\end{document}`)},
			{Path: "figs/photo.png", Kind: "file", Image: &projects.SnapshotImage{SHA256: "abc"}},
		},
	}
	res, err := exec.Compile(t.Context(), compilejobs.Input{
		Snapshot: snap,
		AuxiliaryFiles: map[string][]byte{
			"output.aux": []byte(`\relax`),
		},
		ResolveImage: func(ctx context.Context, file projects.SnapshotFile) ([]byte, error) {
			if file.Path != "figs/photo.png" {
				t.Fatalf("unexpected ResolveImage call for %q", file.Path)
			}
			imageResolved.Store(true)
			return []byte("not-a-slow-png"), nil
		},
	})
	if err != nil {
		t.Fatalf("Compile failed: %v", err)
	}
	if res.Status != compilejobs.StatusSuccess || string(res.Files["output.pdf"]) != "%PDF-1.7 mock\n" {
		t.Fatalf("unexpected compile result: %+v", res)
	}
	if !imageResolved.Load() {
		t.Fatal("expected lazy ResolveImage callback during TAR streaming")
	}
	if attachCalls.Load() != 1 || createCalls.Load() < 1 {
		t.Fatalf("expected 1 attach call and mock container creation, got attach=%d create=%d", attachCalls.Load(), createCalls.Load())
	}

	mu.Lock()
	var gotEntries []string
	for _, list := range stdinSeen {
		gotEntries = append(gotEntries, list...)
	}
	mu.Unlock()
	joined := strings.Join(gotEntries, ",")
	for _, want := range []string{".compile.sh", "result/output.aux", "project/main.tex", "project/figs/photo.png"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("stdin TAR missing %q in %v", want, gotEntries)
		}
	}
}

func TestPNGCacheCrossProjectDiskAndCleanup(t *testing.T) {
	var cache pngCache
	defer cache.close()

	digest := sha256.Sum256([]byte("shared-diagram-png"))
	keyP1 := pngCacheKey{project: "project-a", converter: "png2pdf:v1", source: digest}
	keyP2 := pngCacheKey{project: "project-b", converter: "png2pdf:v1", source: digest}
	payload := []byte("%PDF-1.5 shared")

	cache.put(keyP1, payload)
	if !cache.has(keyP2) {
		t.Fatal("expected cross-project pngCache hit for identical digest and converter")
	}
	if got := cache.get(keyP2); !bytes.Equal(got, payload) {
		t.Fatalf("pngCache.get mismatch: %q", got)
	}
	cacheDir := cache.dir
	cache.close()
	if _, err := os.Stat(cacheDir); !os.IsNotExist(err) {
		t.Fatalf("expected pngCache.close to remove %s, err=%v", cacheDir, err)
	}
}

func TestMemoryGateAdaptiveConcurrency(t *testing.T) {
	t.Setenv("SYNTROFIC_TEX_MIN_FREE_MEMORY_MB", "256")
	var avail atomic.Int64
	avail.Store(100) // Below 256 + 128

	gate := memoryGate{readMB: avail.Load}
	tier := tierForCompiler("pdflatex")

	// Slot #1 must acquire immediately even under low memory.
	rel1, err := gate.acquire(t.Context(), tier)
	if err != nil {
		t.Fatal(err)
	}

	// Slot #2 should wait until memory rises or Slot #1 releases.
	acquired2 := make(chan func(), 1)
	go func() {
		rel2, err := gate.acquire(t.Context(), tier)
		if err == nil {
			acquired2 <- rel2
		}
	}()

	select {
	case <-acquired2:
		t.Fatal("slot #2 acquired while MemAvailable was below minFree+workingMB")
	case <-time.After(60 * time.Millisecond):
	}

	// Cancel a third waiter cleanly.
	waitCtx, cancelWait := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancelWait()
	if _, err := gate.acquire(waitCtx, tier); err == nil {
		t.Fatal("expected canceled third waiter to return context error")
	}

	// Release slot #1 -> slot #2 now becomes active slot #1 immediately.
	rel1()
	rel2 := <-acquired2
	rel2()
}
