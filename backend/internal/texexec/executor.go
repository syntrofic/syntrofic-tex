package texexec

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/pathutil"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/texprofiles"
)

const compileExecCmd = `set -eu
mkdir -p /work/project /work/result /work/texmf-var /work/texmf-config /work/cache
if [ -d /fontcache ] && [ ! -f /work/.fontcache_seeded ]; then
  cp -a /fontcache/. /work/texmf-var/ 2>/dev/null || true
  rm -f /work/texmf-var/.ready
  : > /work/.fontcache_seeded
fi
rm -f /work/.deleted_files /work/.reset_result /work/.compile.sh
rm -rf /work/aux_in
tar -xf - -C /work
if [ -f /work/.reset_result ]; then
  rm -rf /work/result
  mkdir -p /work/result
  rm -f /work/.reset_result
  if [ -d /work/aux_in ]; then
    cp -a /work/aux_in/. /work/result/
    rm -rf /work/aux_in
  fi
fi
if [ -f /work/.deleted_files ]; then
  while IFS= read -r rel || [ -n "$rel" ]; do
    [ -n "$rel" ] && rm -f -- "/work/project/$rel"
  done < /work/.deleted_files
  rm -f /work/.deleted_files
fi
exec /bin/sh /work/.compile.sh`

const (
	Image          = texprofiles.DefaultImage
	DefaultSocket  = "/var/run/docker.sock"
	maxInputBytes  = 256 << 20
	maxOutputBytes = 32 << 20
	maxRuntimeLog  = 16 << 10
)

//go:embed compile.sh
var compileScript string

type Executor struct {
	socket      string
	pythonImage string
	profiles    texprofiles.Catalog
	dockerAPI   *dockerAPIClient
	pngCache    pngCache
	fonts       fontCache
	pool        sandboxPool
	gate        memoryGate
	baseCtx     context.Context
	cancelBase  context.CancelFunc
	apiOnce     sync.Once
	cleanupWG   sync.WaitGroup
}

var (
	_ compilejobs.Executor               = (*Executor)(nil)
	_ compilejobs.StreamingImageExecutor = (*Executor)(nil)
)

var errOutputLimit = errors.New("sandbox output exceeds size limit")

// stagedFileTime is the fixed timestamp applied to staged snapshot files so
// latexmk state preserved between builds compares equal for unchanged input.
var stagedFileTime = time.Unix(946684800, 0)

func New(socket string) (*Executor, error) {
	if socket == "" {
		socket = DefaultSocket
	}
	if !filepath.IsAbs(socket) || strings.ContainsAny(socket, "\r\n\x00") {
		return nil, errors.New("Docker socket must be an absolute local Unix socket path")
	}
	baseCtx, cancelBase := context.WithCancel(context.Background())
	return &Executor{
		socket:     socket,
		dockerAPI:  newDockerAPIClient(socket),
		baseCtx:    baseCtx,
		cancelBase: cancelBase,
	}, nil
}

func (e *Executor) api() *dockerAPIClient {
	e.apiOnce.Do(func() {
		if e.dockerAPI == nil {
			sock := e.socket
			if sock == "" {
				sock = DefaultSocket
			}
			e.dockerAPI = newDockerAPIClient(sock)
		}
	})
	return e.dockerAPI
}

func (e *Executor) bgCtx() context.Context {
	if e.baseCtx != nil {
		return e.baseCtx
	}
	return context.Background()
}

func (e *Executor) StreamsSnapshotImages() bool {
	return true
}

// SetCompileProfiles applies the same configured catalog used by the web process.
func (e *Executor) SetCompileProfiles(catalog texprofiles.Catalog) { e.profiles = catalog }

// Close waits for asynchronous sandbox container removals launched by completed builds.
func (e *Executor) Close(ctx context.Context) error {
	if e.cancelBase != nil {
		e.cancelBase()
	}
	api := e.api()
	e.pool.close(ctx, api)
	fontErr := e.fonts.wait(ctx)
	e.pngCache.close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		e.cleanupWG.Wait()
	}()
	var cleanupErr error
	select {
	case <-done:
	case <-ctx.Done():
		cleanupErr = ctx.Err()
	}
	api.closeIdle()
	return errors.Join(fontErr, cleanupErr)
}

func (e *Executor) Check(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	runtimeName, err := configuredSandboxRuntime()
	if err != nil {
		return err
	}
	api := e.api()
	info, err := api.engineInfo(ctx)
	if err != nil {
		return fmt.Errorf("query local Docker capabilities: %w", err)
	}
	if _, ok := info.Runtimes[runtimeName]; !ok || info.OSType != "linux" {
		return fmt.Errorf("%s runtime on Linux is required", runtimeName)
	}
	if !info.MemoryLimit || !info.SwapLimit || !info.CPUQuota || !info.PidsLimit {
		return errors.New("Docker Engine must honor memory, swap, CPU and PID limits")
	}
	for _, profile := range e.profiles.Profiles() {
		if err := api.imageExists(ctx, profile.Image); err != nil {
			return fmt.Errorf("pinned image for TeX Live profile %q must be present locally: %w", profile.Name, err)
		}
	}
	if image := e.profiles.PNG().Image; image != "" {
		if err := api.imageExists(ctx, image); err != nil {
			return fmt.Errorf("pinned PNG converter image must be present locally: %w", err)
		}
	}

	def := e.profiles.Default()
	e.fonts.warmupAsync(e.bgCtx(), api, def.Image, def.User)
	e.pool.replenishAsync(e.bgCtx(), api, sandboxSpec{
		image:   def.Image,
		user:    def.User,
		runtime: runtimeName,
		tier:    tierForCompiler("pdflatex"),
	})
	return nil
}

func (e *Executor) Compile(ctx context.Context, input compilejobs.Input) (compilejobs.Result, error) {
	snapshot := input.Snapshot
	switch snapshot.Compiler {
	case "latex", "pdflatex", "xelatex", "lualatex":
	default:
		return compilejobs.Result{}, errors.New("unsupported project compiler")
	}
	runtimeName, err := configuredSandboxRuntime()
	if err != nil {
		return compilejobs.Result{}, err
	}
	execution, ok := e.profiles.Execution(snapshot.ImageName, snapshot.Compiler, snapshot.Png2PDF && !input.Draft)
	if !ok || input.Execution.Image != "" && input.Execution != execution {
		return compilejobs.Result{}, errors.New("captured TeX Live toolchain is unavailable")
	}
	if err := validateSnapshotMetadata(snapshot); err != nil {
		return compilejobs.Result{}, err
	}
	auxiliaries := input.AuxiliaryFiles
	if err := validateAuxiliaries(auxiliaries); err != nil {
		return compilejobs.Result{}, err
	}

	var optimizationFallback bool
	var overlays *pngPlan
	if execution.PNG.Image != "" {
		plan, err := e.preparePNGOverlays(ctx, execution.PNG, snapshot, input.ResolveImage)
		if err != nil {
			optimizationFallback = true
			// Auxiliaries can reference images from a prior optimised build.
			auxiliaries = nil
		} else {
			overlays = plan
		}
	}

	seconds := input.TimeoutSeconds
	if seconds <= 0 {
		seconds = e.profiles.CompileTimeoutSeconds()
	}
	timeout := time.Duration(seconds) * time.Second

	api := e.api()
	tier := tierForCompiler(snapshot.Compiler)
	var fontDir string
	if snapshot.Compiler == "lualatex" {
		fontDir = e.fonts.ensure(ctx, api, execution.Image, execution.User)
	}
	spec := sandboxSpec{
		image:        execution.Image,
		user:         execution.User,
		runtime:      runtimeName,
		tier:         tier,
		fontCacheDir: fontDir,
	}

	releaseGate, err := e.gate.acquire(ctx, tier, func() bool {
		return e.pool.evictOneIdle(api)
	})
	if err != nil {
		return compilejobs.Result{}, err
	}
	defer releaseGate()

	acquired, releaseSandbox, err := e.pool.acquireSession(ctx, e.bgCtx(), api, snapshot.ProjectID, spec)
	if err != nil {
		return compilejobs.Result{}, fmt.Errorf("create TeX sandbox: %w", err)
	}
	poisoned := true
	defer func() {
		releaseSandbox(poisoned)
	}()

	sandboxStart := time.Now()
	runCtx, cancelRun := context.WithTimeout(ctx, timeout)
	defer cancelRun()

	plan, err := e.prepareDeltaCompile(runCtx, acquired.session, input, snapshot, overlays, auxiliaries)
	if err != nil {
		return compilejobs.Result{}, err
	}

	maxOut := maxOutputBytes + compilejobs.MaxAuxiliaryBytes
	pr, pw := io.Pipe()
	outPipe := &limitedPipeWriter{pw: pw, limit: maxOut}
	type parseOutcome struct {
		result compilejobs.Result
		err    error
	}
	resCh := make(chan parseOutcome, 1)
	go func() {
		res, parseErr := readResultStream(pr, maxOut)
		if parseErr != nil {
			_ = pr.CloseWithError(parseErr)
		} else {
			_ = pr.Close()
		}
		resCh <- parseOutcome{result: res, err: parseErr}
	}()

	writeStdin := func(w io.Writer) error {
		return e.streamDeltaCompileTar(w, plan)
	}
	execErr := api.execContainer(runCtx, acquired.containerID, []string{"/bin/sh", "-c", compileExecCmd}, writeStdin, outPipe, io.Discard)
	_ = pw.Close()
	parsed := <-resCh

	slog.Info("compile sandbox finished",
		"compiler", snapshot.Compiler,
		"warm_pool", acquired.wasWarm,
		"sticky_session", acquired.session != nil && !acquired.ephemeral,
		"delta_files", len(plan.toWrite),
		"fast_eligible", plan.fastEligible,
		"font_cache", fontDir != "",
		"auxiliary_files", len(auxiliaries),
		"sandbox_ms", time.Since(sandboxStart).Milliseconds(),
	)

	switch {
	case ctx.Err() != nil:
		return compilejobs.Result{}, ctx.Err()
	case errors.Is(runCtx.Err(), context.DeadlineExceeded) || errors.Is(execErr, context.DeadlineExceeded):
		return compilejobs.Result{Status: compilejobs.StatusTimedOut}, nil
	case outPipe.exceeded:
		return compilejobs.Result{Status: compilejobs.StatusFailure}, nil
	case execErr != nil:
		return compilejobs.Result{}, fmt.Errorf("execute TeX sandbox: %w", execErr)
	case parsed.err != nil:
		return compilejobs.Result{}, parsed.err
	}
	poisoned = false
	if acquired.session != nil {
		acquired.session.syncedFiles = plan.nextSynced
		acquired.session.auxOwnerKey = plan.ownerKey
		acquired.session.auxReady = parsed.result.Status == compilejobs.StatusSuccess && len(parsed.result.AuxiliaryFiles) > 0
		if plan.preambleHash != "" {
			if acquired.session.preambleHash == plan.preambleHash {
				acquired.session.preambleUses++
			} else {
				acquired.session.preambleHash = plan.preambleHash
				acquired.session.preambleUses = 1
			}
		} else {
			acquired.session.preambleHash = ""
			acquired.session.preambleUses = 0
		}
	}
	parsed.result.OptimizationFallback = optimizationFallback
	return parsed.result, nil
}

type deltaTarEntry struct {
	path    string
	content []byte
	stamp   time.Time
}

type deltaCompilePlan struct {
	wrapper      string
	resetResult  bool
	auxFiles     map[string][]byte
	deletedPaths []string
	toWrite      []deltaTarEntry
	nextSynced   map[string]syncedFileMeta
	ownerKey     string
	fastEligible bool
	preambleHash string
}

func (e *Executor) prepareDeltaCompile(
	ctx context.Context,
	sess *projectSession,
	input compilejobs.Input,
	snapshot projects.Snapshot,
	overlays *pngPlan,
	auxiliaries map[string][]byte,
) (deltaCompilePlan, error) {
	ownerKey := ""
	if input.UserID != "" && input.AuxiliaryKey != "" {
		ownerKey = input.UserID + "\x00" + input.AuxiliaryKey
	} else if input.UserID != "" {
		ownerKey = input.UserID
	}

	var prevSynced map[string]syncedFileMeta
	if sess != nil {
		prevSynced = sess.syncedFiles
	}
	reuseInContainerAux := sess != nil && !input.ColdCompile && len(auxiliaries) > 0 &&
		sess.auxReady && ownerKey != "" && sess.auxOwnerKey == ownerKey

	nextSynced := make(map[string]syncedFileMeta, len(snapshot.Files))
	var toWrite []deltaTarEntry
	nonTexChanged := false
	total := 0
	var rootSource []byte

	for _, file := range snapshot.Files {
		var content []byte
		var knownDigest [32]byte
		var hasKnownDigest bool

		if data, ok := overlays.lookup(&e.pngCache, file.Path); ok {
			content = data
		} else if file.Image != nil && file.Content == nil && len(file.Image.SHA256) == 64 {
			rawHash, hexErr := hex.DecodeString(file.Image.SHA256)
			if hexErr == nil && len(rawHash) == 32 {
				copy(knownDigest[:], rawHash)
				hasKnownDigest = true
				if prev, exists := prevSynced[file.Path]; exists && prev.sha256 == knownDigest && prev.size == file.Image.Size {
					if file.Image.Size > maxInputBytes-total {
						return deltaCompilePlan{}, errors.New("invalid or oversized project snapshot")
					}
					total += file.Image.Size
					nextSynced[file.Path] = prev
					continue
				}
			}
			var err error
			content, err = resolveSnapshotFile(ctx, file, input.ResolveImage)
			if err != nil {
				return deltaCompilePlan{}, err
			}
		} else {
			var err error
			content, err = resolveSnapshotFile(ctx, file, input.ResolveImage)
			if err != nil {
				return deltaCompilePlan{}, err
			}
		}

		if len(content) > maxInputBytes-total {
			return deltaCompilePlan{}, errors.New("invalid or oversized project snapshot")
		}
		total += len(content)
		if file.Path == snapshot.RootDocumentPath {
			rootSource = content
		}

		if !hasKnownDigest {
			knownDigest = sha256.Sum256(content)
		}
		meta := syncedFileMeta{sha256: knownDigest, size: len(content)}
		nextSynced[file.Path] = meta

		if prev, exists := prevSynced[file.Path]; exists && prev == meta {
			continue
		}
		if !strings.EqualFold(path.Ext(file.Path), ".tex") {
			nonTexChanged = true
		}
		stamp := stagedFileTime.Add(time.Duration(crc32.ChecksumIEEE(content)%86400) * time.Second)
		toWrite = append(toWrite, deltaTarEntry{
			path:    file.Path,
			content: content,
			stamp:   stamp,
		})
	}

	var deleted []string
	for oldPath := range prevSynced {
		if _, exists := nextSynced[oldPath]; !exists {
			deleted = append(deleted, oldPath)
			if !strings.EqualFold(path.Ext(oldPath), ".tex") {
				nonTexChanged = true
			}
		}
	}

	preambleHash, preambleLines := extractPreambleHash(rootSource)
	fastEligible := reuseInContainerAux && !nonTexChanged &&
		(snapshot.Compiler == "pdflatex" || snapshot.Compiler == "xelatex" || snapshot.Compiler == "lualatex")
	useFmt := false
	if fastEligible && snapshot.Compiler == "pdflatex" && !input.Draft && preambleHash != "" && sess != nil {
		if (sess.preambleHash == preambleHash && sess.preambleUses >= 2) || preambleLines >= 15 {
			useFmt = true
		}
	}

	wrapper := fmt.Sprintf("set -- %s %s %s %s %s %s %s %s\n%s",
		shellQuote(snapshot.Compiler),
		shellQuote(snapshot.RootDocumentPath),
		strconv.FormatBool(input.Draft),
		strconv.FormatBool(input.StopOnFirstError),
		strconv.FormatBool(input.FileLineErrors),
		strconv.FormatBool(fastEligible),
		shellQuote(preambleHash),
		strconv.FormatBool(useFmt),
		compileScript,
	)

	var auxToSend map[string][]byte
	if !reuseInContainerAux && !input.ColdCompile && len(auxiliaries) > 0 {
		auxToSend = auxiliaries
	}

	return deltaCompilePlan{
		wrapper:      wrapper,
		resetResult:  !reuseInContainerAux,
		auxFiles:     auxToSend,
		deletedPaths: deleted,
		toWrite:      toWrite,
		nextSynced:   nextSynced,
		ownerKey:     ownerKey,
		fastEligible: fastEligible,
		preambleHash: preambleHash,
	}, nil
}

func extractPreambleHash(root []byte) (string, int) {
	if len(root) == 0 {
		return "", 0
	}
	idx := bytes.Index(root, []byte(`\begin{document}`))
	if idx <= 0 {
		return "", 0
	}
	preamble := root[:idx]
	lines := bytes.Count(preamble, []byte{'\n'}) + 1
	sum := sha256.Sum256(preamble)
	return hex.EncodeToString(sum[:8]), lines
}

func (e *Executor) streamDeltaCompileTar(w io.Writer, plan deltaCompilePlan) error {
	tw := tar.NewWriter(w)
	if err := writeTarEntry(tw, ".compile.sh", []byte(plan.wrapper), stagedFileTime); err != nil {
		return err
	}
	if plan.resetResult {
		if err := writeTarEntry(tw, ".reset_result", nil, stagedFileTime); err != nil {
			return err
		}
		for name, content := range plan.auxFiles {
			if err := writeTarEntry(tw, "aux_in/"+name, content, stagedFileTime); err != nil {
				return err
			}
		}
	}
	if len(plan.deletedPaths) > 0 {
		list := strings.Join(plan.deletedPaths, "\n") + "\n"
		if err := writeTarEntry(tw, ".deleted_files", []byte(list), stagedFileTime); err != nil {
			return err
		}
	}
	for _, entry := range plan.toWrite {
		if err := writeTarEntry(tw, "project/"+entry.path, entry.content, entry.stamp); err != nil {
			return err
		}
	}
	return tw.Close()
}

func writeTarEntry(tw *tar.Writer, name string, data []byte, modTime time.Time) error {
	hdr := &tar.Header{
		Name:    name,
		Mode:    0644,
		Size:    int64(len(data)),
		ModTime: modTime,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func resolveSnapshotFile(
	ctx context.Context,
	file projects.SnapshotFile,
	resolve func(context.Context, projects.SnapshotFile) ([]byte, error),
) ([]byte, error) {
	if file.Image == nil || file.Content != nil || resolve == nil {
		return file.Content, nil
	}
	return resolve(ctx, file)
}

func validateSnapshotMetadata(snapshot projects.Snapshot) error {
	if !validPath(snapshot.RootDocumentPath) {
		return errors.New("invalid project root document")
	}
	total := 0
	hasRoot := false
	for _, file := range snapshot.Files {
		if !validPath(file.Path) || len(file.Content) > maxInputBytes-total {
			return errors.New("invalid or oversized project snapshot")
		}
		total += len(file.Content)
		hasRoot = hasRoot || file.Path == snapshot.RootDocumentPath
	}
	if !hasRoot {
		return errors.New("root document is missing from the project snapshot")
	}
	return nil
}

type sandboxExtra struct {
	binds []string
	tmpfs map[string]string
	env   []string
}

func (e *Executor) runSandboxTiered(ctx context.Context, directory string, timeout time.Duration,
	maxOutput int, image, user string, tier sandboxTier, entrypoint string, args ...string) ([]byte, error) {
	return e.runSandboxCustom(ctx, directory, timeout, maxOutput, image, user, tier, nil, sandboxExtra{}, entrypoint, args...)
}

func (e *Executor) runSandboxInImage(ctx context.Context, directory string, timeout time.Duration,
	maxOutput int, image, user, entrypoint string, args ...string) ([]byte, error) {
	return e.runSandboxCustom(ctx, directory, timeout, maxOutput, image, user, tierForCompiler("pdflatex"), nil, sandboxExtra{}, entrypoint, args...)
}

func (e *Executor) runSandboxCustom(ctx context.Context, directory string, timeout time.Duration,
	maxOutput int, image, user string, tier sandboxTier, logs io.Writer, extra sandboxExtra, entrypoint string, args ...string) ([]byte, error) {
	name := filepath.Base(directory)
	api := e.api()
	runtimeName, err := configuredSandboxRuntime()
	if err != nil {
		return nil, err
	}

	releaseGate, err := e.gate.acquire(ctx, tier, func() bool {
		return e.pool.evictOneIdle(api)
	})
	if err != nil {
		return nil, err
	}
	defer releaseGate()

	binds := make([]string, 0, 1+len(extra.binds))
	binds = append(binds, filepath.Join(directory, "input")+":/input:ro")
	binds = append(binds, extra.binds...)

	env := make([]string, 0, 3+len(extra.env))
	env = append(env, "TEXMFVAR=/work/texmf-var", "TEXMFCONFIG=/work/texmf-config", "XDG_CACHE_HOME=/work/cache")
	env = append(env, extra.env...)

	cfg := dockerContainerConfig{
		Image:           image,
		User:            user,
		AttachStdout:    true,
		AttachStderr:    true,
		Env:             env,
		Entrypoint:      []string{entrypoint},
		Cmd:             args,
		NetworkDisabled: true,
		HostConfig:      tier.hostConfigBase(runtimeName, binds, extra.tmpfs),
	}

	createCtx, cancelCreate := context.WithTimeout(ctx, 15*time.Second)
	id, err := api.createContainer(createCtx, name, cfg)
	cancelCreate()
	if err != nil {
		return nil, fmt.Errorf("create TeX sandbox: %w", err)
	}

	// A deadline during start or run can leave a container still running on the
	// bind-mounted directory. Remove synchronously on failure/cancel so host
	// cleanup never races a live container; on clean exit, clean asynchronously.
	syncCleanup := true
	defer func() {
		e.removeSandbox(ctx, id, syncCleanup)
	}()

	runCtx, cancelRun := context.WithTimeout(ctx, timeout)
	defer cancelRun()
	stdout, stderr := boundedOutput{limit: maxOutput}, boundedOutput{limit: maxRuntimeLog}
	var errWriter io.Writer = &stderr
	if logs != nil {
		errWriter = logs
	}
	if err := api.streamContainer(runCtx, id, true, nil, &stdout, errWriter); err != nil {
		if runCtx.Err() != nil {
			return nil, runCtx.Err()
		}
		// The attached output can include private source and file names.
		return nil, fmt.Errorf("execute TeX sandbox: %w", err)
	}
	if stdout.exceeded {
		return nil, errOutputLimit
	}
	syncCleanup = false
	return stdout.data.Bytes(), nil
}

func (e *Executor) removeSandbox(ctx context.Context, id string, synchronous bool) {
	if id == "" {
		return
	}
	remove := func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = e.api().removeContainer(cleanup, id)
	}
	if synchronous {
		remove()
		return
	}
	e.cleanupWG.Add(1)
	go func() {
		defer e.cleanupWG.Done()
		remove()
	}()
}

func stage(snapshot projects.Snapshot) (string, error) {
	if !validPath(snapshot.RootDocumentPath) {
		return "", errors.New("invalid project root document")
	}
	directory, err := os.MkdirTemp("", "syntrofic-tex-compile-")
	if err != nil {
		return "", err
	}
	staged := false
	defer func() {
		if !staged {
			os.RemoveAll(directory)
		}
	}()
	// The outer directory is private on the host. The separately mounted
	// input subtree is readable by the unprivileged container user.
	input := filepath.Join(directory, "input")
	if err := os.Mkdir(input, 0755); err != nil {
		return "", err
	}
	var total int
	hasRoot := false
	for _, file := range snapshot.Files {
		if !validPath(file.Path) || len(file.Content) > maxInputBytes-total {
			return "", errors.New("invalid or oversized project snapshot")
		}
		total += len(file.Content)
		hasRoot = hasRoot || file.Path == snapshot.RootDocumentPath
		target := filepath.Join(input, filepath.FromSlash(file.Path))
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return "", err
		}
		handle, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
		if err != nil {
			return "", err
		}
		_, writeErr := handle.Write(file.Content)
		if err := errors.Join(writeErr, handle.Close()); err != nil {
			return "", err
		}
		// Content-derived mtimes let latexmk's preserved state file recognise
		// unchanged inputs on the next build, while any edit moves the mtime
		// and forces a rerun.
		stamp := stagedFileTime.Add(time.Duration(crc32.ChecksumIEEE(file.Content)%86400) * time.Second)
		if err := os.Chtimes(target, stamp, stamp); err != nil {
			return "", err
		}
	}
	if !hasRoot {
		return "", errors.New("root document is missing from the project snapshot")
	}
	staged = true
	return directory, nil
}

func validPath(value string) bool {
	return pathutil.ValidRelativePath(value)
}

type boundedOutput struct {
	data     bytes.Buffer
	limit    int
	exceeded bool
}

func (b *boundedOutput) Write(value []byte) (int, error) {
	allowed := min(b.limit-b.data.Len(), len(value))
	_, _ = b.data.Write(value[:allowed])
	b.exceeded = b.exceeded || allowed < len(value)
	return len(value), nil
}

type limitedPipeWriter struct {
	pw       *io.PipeWriter
	limit    int
	written  int
	exceeded bool
}

func (w *limitedPipeWriter) Write(p []byte) (int, error) {
	if w.exceeded {
		return len(p), nil
	}
	if len(p) > w.limit-w.written {
		w.exceeded = true
		_ = w.pw.CloseWithError(errOutputLimit)
		return len(p), nil
	}
	n, err := w.pw.Write(p)
	w.written += n
	if err != nil {
		// Swallow pipe closure triggered by readResultStream rejecting an
		// invalid entry so streamContainer can finish cleanly and report
		// parsed.err instead of a generic stream error.
		return len(p), nil
	}
	return n, nil
}

func readResult(archive []byte) (compilejobs.Result, error) {
	return readResultStream(bytes.NewReader(archive), len(archive))
}

func readResultStream(src io.Reader, limit int) (compilejobs.Result, error) {
	result := compilejobs.Result{Files: make(map[string][]byte), AuxiliaryFiles: make(map[string][]byte)}
	reader := tar.NewReader(src)
	auxiliaryBytes, publicBytes := 0, 0
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return compilejobs.Result{}, err
		}
		public := true
		switch header.Name {
		case "status", "output.pdf", "output.log", "output.synctex.gz", "output.blg", "output.bbl", "output.aux", "output.xdv",
			"output.idx", "output.ind", "output.ilg", "output.gls", "output.glo", "output.glg", "output.bcf", "output.run.xml",
			"output.acn", "output.acr", "output.alg", "output.fls", "output.toc", "output.lof", "output.lot", "output.out":
		default:
			public = false
		}
		auxiliary := compilejobs.IsAuxiliaryFile(header.Name)
		if !public && !auxiliary {
			return compilejobs.Result{}, errors.New("unexpected compile artifact")
		}
		if header.Typeflag != tar.TypeReg || header.Size > maxOutputBytes {
			return compilejobs.Result{}, errors.New("invalid compile artifact")
		}
		data, err := io.ReadAll(reader)
		if err != nil {
			return compilejobs.Result{}, err
		}
		if header.Name == "status" {
			if result.Status != "" {
				return compilejobs.Result{}, errors.New("duplicate compile status")
			}
			result.Status = strings.TrimSpace(string(data))
			continue
		}
		if _, exists := result.Files[header.Name]; exists {
			return compilejobs.Result{}, errors.New("duplicate compile artifact")
		}
		if _, exists := result.AuxiliaryFiles[header.Name]; exists {
			return compilejobs.Result{}, errors.New("duplicate compile auxiliary")
		}
		if auxiliary {
			auxiliaryBytes += len(data)
			result.AuxiliaryFiles[header.Name] = data
		}
		if public {
			publicBytes += len(data)
			if publicBytes > maxOutputBytes {
				return compilejobs.Result{}, errors.New("compilation artifacts exceed size limit")
			}
			result.Files[header.Name] = data
		}
	}
	if limit > 0 {
		_, _ = io.CopyN(io.Discard, src, int64(limit))
	}

	if auxiliaryBytes > compilejobs.MaxAuxiliaryBytes || result.Status != compilejobs.StatusSuccess {
		result.AuxiliaryFiles = nil
	}

	switch result.Status {
	case compilejobs.StatusFailure, compilejobs.StatusStoppedOnFirstError:
		return result, nil
	case compilejobs.StatusSuccess:
		if bytes.HasPrefix(result.Files["output.pdf"], []byte("%PDF-")) {
			return result, nil
		}
	}
	return compilejobs.Result{}, errors.New("invalid compile result")
}
