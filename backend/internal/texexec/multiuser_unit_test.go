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
	t.Setenv("SYNTROFIC_TEX_SESSION_POOL_SIZE", "4")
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
	execSeq := 0
	running := make(map[string]bool)
	execContainerMap := make(map[string]string)
	execCodeMap := make(map[string]int)
	var stdinLog [][]string
	var execContainers []string
	var execCalls, createCalls, deleteCalls atomic.Int32
	var forceFailExec atomic.Bool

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
		case r.Method == http.MethodPost && strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/exec"):
			containerID := strings.TrimSuffix(strings.TrimPrefix(path, "/containers/"), "/exec")
			mu.Lock()
			execSeq++
			execID := fmt.Sprintf("exec-%d", execSeq)
			execContainerMap[execID] = containerID
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{"Id": execID})
		case r.Method == http.MethodPost && strings.HasPrefix(path, "/exec/") && strings.HasSuffix(path, "/start"):
			execCalls.Add(1)
			execID := strings.TrimSuffix(strings.TrimPrefix(path, "/exec/"), "/start")
			_, _ = io.Copy(io.Discard, r.Body)
			mu.Lock()
			execContainers = append(execContainers, execContainerMap[execID])
			mu.Unlock()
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
			stdinLog = append(stdinLog, entries)
			if forceFailExec.Load() {
				execCodeMap[execID] = 137
			} else {
				execCodeMap[execID] = 0
			}
			mu.Unlock()

			if !forceFailExec.Load() {
				outTar := buildTar(t, []struct {
					name string
					body []byte
					flag byte
				}{
					{name: "status", body: []byte("success\n")},
					{name: "output.pdf", body: []byte("%PDF-1.7 mock\n")},
					{name: "output.log", body: []byte("mock log\n")},
					{name: "output.aux", body: []byte("\\relax\n")},
				})
				writeFrame(conn, 1, outTar)
			}
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/exec/") && strings.HasSuffix(path, "/json"):
			execID := strings.TrimSuffix(strings.TrimPrefix(path, "/exec/"), "/json")
			mu.Lock()
			code := execCodeMap[execID]
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"Running": false, "ExitCode": code})
		case r.Method == http.MethodDelete && strings.HasPrefix(path, "/containers/"):
			deleteCalls.Add(1)
			id := strings.TrimPrefix(path, "/containers/")
			mu.Lock()
			delete(running, id)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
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

	photoBytes := []byte("not-a-slow-png")
	photoSum := fmt.Sprintf("%x", sha256.Sum256(photoBytes))
	var imageResolves atomic.Int32
	resolveFn := func(ctx context.Context, file projects.SnapshotFile) ([]byte, error) {
		if file.Path != "figs/photo.png" {
			t.Fatalf("unexpected ResolveImage call for %q", file.Path)
		}
		imageResolves.Add(1)
		return photoBytes, nil
	}

	// Build #1 (proj-1, user-1): cold session resolves photo.png and sends aux_in + .reset_result.
	snap1 := projects.Snapshot{
		ProjectID:        "proj-1",
		RootDocumentPath: "main.tex",
		Compiler:         "pdflatex",
		Files: []projects.SnapshotFile{
			{Path: "main.tex", Content: []byte(`\documentclass{article}\begin{document}v1\end{document}`)},
			{Path: "figs/photo.png", Kind: "file", Image: &projects.SnapshotImage{SHA256: photoSum, Size: len(photoBytes)}},
		},
	}
	res1, err := exec.Compile(t.Context(), compilejobs.Input{
		UserID:         "user-1",
		AuxiliaryKey:   "aux-a",
		Snapshot:       snap1,
		AuxiliaryFiles: map[string][]byte{"output.aux": []byte(`\relax`)},
		ResolveImage:   resolveFn,
	})
	if err != nil || res1.Status != compilejobs.StatusSuccess || string(res1.Files["output.pdf"]) != "%PDF-1.7 mock\n" {
		t.Fatalf("build 1 failed: %+v, %v", res1, err)
	}
	if imageResolves.Load() != 1 {
		t.Fatalf("expected 1 ResolveImage call on build 1, got %d", imageResolves.Load())
	}

	// Build #2 (proj-1, same user-1 & auxKey, only main.tex changed): reuses same container, skips ResolveImage & aux_in.
	snap2 := snap1
	snap2.Files = []projects.SnapshotFile{
		{Path: "main.tex", Content: []byte(`\documentclass{article}\begin{document}v2\end{document}`)},
		{Path: "figs/photo.png", Kind: "file", Image: &projects.SnapshotImage{SHA256: photoSum, Size: len(photoBytes)}},
	}
	res2, err := exec.Compile(t.Context(), compilejobs.Input{
		UserID:         "user-1",
		AuxiliaryKey:   "aux-a",
		Snapshot:       snap2,
		AuxiliaryFiles: map[string][]byte{"output.aux": []byte(`\relax`)},
		ResolveImage:   resolveFn,
	})
	if err != nil || res2.Status != compilejobs.StatusSuccess {
		t.Fatalf("build 2 failed: %+v, %v", res2, err)
	}
	if imageResolves.Load() != 1 {
		t.Fatalf("sticky delta sync should NOT re-read unchanged image, resolves=%d", imageResolves.Load())
	}

	// Build #3 (proj-1, different user-2): reuses proj-1 container but resets /work/result for auxiliary isolation.
	if _, err := exec.Compile(t.Context(), compilejobs.Input{
		UserID:       "user-2",
		AuxiliaryKey: "aux-a",
		Snapshot:     snap2,
		ResolveImage: resolveFn,
	}); err != nil {
		t.Fatalf("build 3 failed: %v", err)
	}

	// Build #4 (distinct proj-2): MUST NOT reuse proj-1's container.
	snapOther := snap2
	snapOther.ProjectID = "proj-2"
	if _, err := exec.Compile(t.Context(), compilejobs.Input{
		UserID:       "user-1",
		AuxiliaryKey: "aux-a",
		Snapshot:     snapOther,
		ResolveImage: resolveFn,
	}); err != nil {
		t.Fatalf("build 4 failed: %v", err)
	}

	mu.Lock()
	cids := append([]string(nil), execContainers...)
	logs := append([][]string(nil), stdinLog...)
	mu.Unlock()

	if len(cids) != 4 || cids[0] != cids[1] || cids[1] != cids[2] || cids[3] == cids[0] {
		t.Fatalf("unexpected container isolation sequence: %v", cids)
	}
	joined1 := strings.Join(logs[0], ",")
	for _, want := range []string{".compile.sh", ".reset_result", "aux_in/output.aux", "project/main.tex", "project/figs/photo.png"} {
		if !strings.Contains(joined1, want) {
			t.Fatalf("build 1 TAR missing %q in %v", want, logs[0])
		}
	}
	joined2 := strings.Join(logs[1], ",")
	if !strings.Contains(joined2, "project/main.tex") || strings.Contains(joined2, "photo.png") || strings.Contains(joined2, ".reset_result") || strings.Contains(joined2, "aux_in/") {
		t.Fatalf("build 2 delta TAR had unexpected entries: %v", logs[1])
	}
	joined3 := strings.Join(logs[2], ",")
	if !strings.Contains(joined3, ".reset_result") {
		t.Fatalf("build 3 by different user must reset /work/result, got %v", logs[2])
	}

	// Poisoned exec failure must immediately evict and delete the project session container.
	prevDeletes := deleteCalls.Load()
	forceFailExec.Store(true)
	if _, err := exec.Compile(t.Context(), compilejobs.Input{
		UserID:       "user-1",
		AuxiliaryKey: "aux-a",
		Snapshot:     snap2,
		ResolveImage: resolveFn,
	}); err == nil {
		t.Fatal("expected failed exec to return error")
	}
	if deleteCalls.Load() <= prevDeletes {
		t.Fatalf("expected poisoned exec failure to immediately delete container")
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
	rel1, err := gate.acquire(t.Context(), tier, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Slot #2 should wait until memory rises or Slot #1 releases.
	acquired2 := make(chan func(), 1)
	go func() {
		rel2, err := gate.acquire(t.Context(), tier, nil)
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
	if _, err := gate.acquire(waitCtx, tier, nil); err == nil {
		t.Fatal("expected canceled third waiter to return context error")
	}

	// Release slot #1 -> slot #2 now becomes active slot #1 immediately.
	rel1()
	rel2 := <-acquired2
	rel2()
}

func TestSandboxSpecFontCachePreservesSystemTexmfsysvar(t *testing.T) {
	cfg := sandboxSpec{
		image:        "example/texlive:1",
		user:         "1000:1000",
		tier:         tierForCompiler("lualatex"),
		fontCacheDir: "/tmp/fc",
	}.containerConfig()

	if len(cfg.HostConfig.Binds) != 1 || cfg.HostConfig.Binds[0] != "/tmp/fc:/fontcache:ro" {
		t.Fatalf("unexpected binds: %v", cfg.HostConfig.Binds)
	}
	for _, envVar := range cfg.Env {
		if strings.HasPrefix(envVar, "TEXMFSYSVAR=") || strings.HasPrefix(envVar, "TEXMFCACHE=") {
			t.Fatalf("fontCache must not shadow system TEXMFSYSVAR or override TEXMFCACHE: %q", envVar)
		}
	}
	if !strings.Contains(compileExecCmd, ".fontcache_seeded") {
		t.Fatal("compileExecCmd must seed writable /work/texmf-var once from /fontcache")
	}
}
