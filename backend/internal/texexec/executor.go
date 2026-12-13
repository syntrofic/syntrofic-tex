package texexec

import (
	"archive/tar"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/texprofiles"
)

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
	pngCache    pngCache
	cleanupWG   sync.WaitGroup
}

var _ compilejobs.Executor = (*Executor)(nil)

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
	return &Executor{socket: socket}, nil
}

// SetCompileProfiles applies the same configured catalog used by the web process.
func (e *Executor) SetCompileProfiles(catalog texprofiles.Catalog) { e.profiles = catalog }

// Close waits for asynchronous sandbox container removals launched by completed builds.
func (e *Executor) Close(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.cleanupWG.Wait()
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *Executor) Check(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var info struct {
		OSType      string
		Runtimes    map[string]json.RawMessage
		MemoryLimit bool
		SwapLimit   bool
		CPUQuota    bool `json:"CpuCfsQuota"`
		PidsLimit   bool
	}
	out, err := e.docker(ctx, "info", "--format", "{{json .}}")
	if err != nil {
		return fmt.Errorf("query local Docker capabilities: %w", err)
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return fmt.Errorf("parse Docker capabilities: %w", err)
	}
	if _, ok := info.Runtimes["runsc"]; !ok || info.OSType != "linux" {
		return errors.New("gVisor runsc runtime on Linux is required")
	}
	if !info.MemoryLimit || !info.SwapLimit || !info.CPUQuota || !info.PidsLimit {
		return errors.New("Docker Engine must honor memory, swap, CPU and PID limits")
	}
	for _, profile := range e.profiles.Profiles() {
		if _, err := e.docker(ctx, "image", "inspect", "--format", "{{.ID}}", "--", profile.Image); err != nil {
			return fmt.Errorf("pinned image for TeX Live profile %q must be present locally: %w", profile.Name, err)
		}
	}
	if image := e.profiles.PNG().Image; image != "" {
		if _, err := e.docker(ctx, "image", "inspect", "--format", "{{.ID}}", "--", image); err != nil {
			return fmt.Errorf("pinned PNG converter image must be present locally: %w", err)
		}
	}
	return nil
}

func (e *Executor) Compile(ctx context.Context, input compilejobs.Input) (compilejobs.Result, error) {
	snapshot := input.Snapshot
	switch snapshot.Compiler {
	case "latex", "pdflatex", "xelatex", "lualatex":
	default:
		return compilejobs.Result{}, errors.New("unsupported project compiler")
	}
	execution, ok := e.profiles.Execution(snapshot.ImageName, snapshot.Compiler, snapshot.Png2PDF && !input.Draft)
	if !ok || input.Execution.Image != "" && input.Execution != execution {
		return compilejobs.Result{}, errors.New("captured TeX Live toolchain is unavailable")
	}

	directory, err := stage(snapshot)
	if err != nil {
		return compilejobs.Result{}, err
	}
	defer os.RemoveAll(directory)
	cacheMount, err := stageAuxiliaries(directory, input.AuxiliaryFiles)
	if err != nil {
		return compilejobs.Result{}, err
	}
	var optimizationFallback bool
	if execution.PNG.Image != "" {
		mount, err := e.optimizePNG(ctx, execution.PNG, snapshot, directory)
		if err != nil {
			optimizationFallback = true
			// Auxiliaries can reference images from a prior optimised build.
			cacheMount = nil
		} else {
			cacheMount = append(cacheMount, mount...)
		}
	}
	seconds := input.TimeoutSeconds
	if seconds <= 0 {
		seconds = e.profiles.CompileTimeoutSeconds()
	}
	sandboxStart := time.Now()
	output, err := e.runSandboxCustom(ctx, directory, time.Duration(seconds)*time.Second, maxOutputBytes+compilejobs.MaxAuxiliaryBytes,
		execution.Image, execution.User, nil, cacheMount, "/bin/sh", "-c", compileScript, "syntrofic-tex", snapshot.Compiler, snapshot.RootDocumentPath,
		strconv.FormatBool(input.Draft), strconv.FormatBool(input.StopOnFirstError), strconv.FormatBool(input.FileLineErrors))
	slog.Info("compile sandbox finished", "compiler", snapshot.Compiler,
		"auxiliary_files", len(input.AuxiliaryFiles), "sandbox_ms", time.Since(sandboxStart).Milliseconds())
	switch {
	case ctx.Err() != nil:
		return compilejobs.Result{}, ctx.Err()
	case errors.Is(err, context.DeadlineExceeded):
		return compilejobs.Result{Status: compilejobs.StatusTimedOut}, nil
	case errors.Is(err, errOutputLimit):
		return compilejobs.Result{Status: compilejobs.StatusFailure}, nil
	case err != nil:
		return compilejobs.Result{}, err
	}
	result, err := readResult(output)
	result.OptimizationFallback = optimizationFallback
	return result, err
}

func (e *Executor) runSandbox(ctx context.Context, directory string, timeout time.Duration, maxOutput int,
	entrypoint string, args ...string) ([]byte, error) {
	profile := e.profiles.Default()
	return e.runSandboxInImage(ctx, directory, timeout, maxOutput, profile.Image, profile.User, entrypoint, args...)
}

func (e *Executor) runSandboxInImage(ctx context.Context, directory string, timeout time.Duration,
	maxOutput int, image, user, entrypoint string, args ...string) (output []byte, err error) {
	return e.runSandboxCustom(ctx, directory, timeout, maxOutput, image, user, nil, nil, entrypoint, args...)
}

func (e *Executor) runSandboxCustom(ctx context.Context, directory string, timeout time.Duration,
	maxOutput int, image, user string, logs io.Writer, options []string, entrypoint string, args ...string) (output []byte, err error) {
	name := filepath.Base(directory)

	// A deadline during create or start can leave a container still running on
	// the bind-mounted directory. On errors/timeouts/cancellations, remove the
	// container synchronously before returning so os.RemoveAll never races a
	// live container; on clean exit, remove asynchronously tracked by cleanupWG.
	syncCleanup := true
	defer func() {
		if syncCleanup {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			_, _ = e.docker(cleanup, "rm", "--force", name)
			return
		}
		e.cleanupWG.Add(1)
		go func() {
			defer e.cleanupWG.Done()
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			_, _ = e.docker(cleanup, "rm", "--force", name)
		}()
	}()

	sandbox := []string{"create",
		"--name=" + name, "--pull=never", "--runtime=runsc", "--network=none", "--ipc=none",
		"--read-only", "--user=" + user, "--cap-drop=ALL", "--security-opt=no-new-privileges",
		"--cpus=1", "--memory=768m", "--memory-swap=768m", "--pids-limit=128", "--log-driver=none",
		"--mount", "type=bind,source=" + filepath.Join(directory, "input") + ",target=/input,readonly",
		"--tmpfs", "/work:size=192m,mode=1777,nosuid,nodev,noexec",
		"--tmpfs", "/tmp:size=32m,mode=1777,nosuid,nodev,noexec",
		"--env", "TEXMFVAR=/work/texmf-var", "--env", "TEXMFCONFIG=/work/texmf-config",
		"--env", "XDG_CACHE_HOME=/work/cache"}
	sandbox = append(sandbox, options...)
	sandbox = append(sandbox, "--entrypoint", entrypoint, image)
	createCtx, cancelCreate := context.WithTimeout(ctx, 15*time.Second)
	_, err = e.docker(createCtx, append(sandbox, args...)...)
	cancelCreate()
	if err != nil {
		return nil, fmt.Errorf("create TeX sandbox: %w", err)
	}

	runCtx, cancelRun := context.WithTimeout(ctx, timeout)
	defer cancelRun()
	cmd := e.command(runCtx, "start", "--attach", name)
	stdout, stderr := boundedOutput{limit: maxOutput}, boundedOutput{limit: maxRuntimeLog}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if logs != nil {
		cmd.Stderr = logs
	}
	if err := cmd.Run(); err != nil {
		switch {
		case runCtx.Err() != nil:
			return nil, runCtx.Err()
		default:
			// The attached output can include private source and file names.
			return nil, fmt.Errorf("execute TeX sandbox: %w", err)
		}
	}
	if stdout.exceeded {
		return nil, errOutputLimit
	}
	syncCleanup = false
	return stdout.data.Bytes(), nil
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
	return value != "" && value != "." && value != ".." && !strings.HasPrefix(value, "../") &&
		!path.IsAbs(value) && path.Clean(value) == value && !strings.ContainsRune(value, '\\') &&
		strings.IndexFunc(value, unicode.IsControl) < 0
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

func (e *Executor) command(ctx context.Context, args ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, "docker", append([]string{"--host=unix://" + e.socket}, args...)...)
	command.WaitDelay = 2 * time.Second
	return command
}

func (e *Executor) docker(ctx context.Context, args ...string) ([]byte, error) {
	cmd := e.command(ctx, args...)
	result := boundedOutput{limit: 1 << 20}
	cmd.Stdout, cmd.Stderr = &result, &result
	err := cmd.Run()
	return result.data.Bytes(), err
}

func readResult(archive []byte) (compilejobs.Result, error) {
	result := compilejobs.Result{Files: make(map[string][]byte), AuxiliaryFiles: make(map[string][]byte)}
	reader := tar.NewReader(bytes.NewReader(archive))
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
