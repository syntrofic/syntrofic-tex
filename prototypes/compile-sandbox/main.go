package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	texLiveImage = "ghcr.io/ayaka-notes/texlive-full:2026.1@sha256:78f172648c2740bf9fe838863c2123bb043e4283cc3ec424e77733054dca47aa"
	archiveLimit = 2 << 20
	logLimit     = 128 << 10
)

//go:embed fixture/*
var fixture embed.FS

//go:embed compile.sh
var compileScript string

var artifactNames = []string{
	"paper.pdf", "paper.log", "paper.bbl", "paper.synctex.gz", "synctex-view.txt", "synctex-edit.txt",
}

func main() {
	parallel := flag.Int("parallel", 1, "number of independent compiles to run concurrently")
	timeout := flag.Duration("timeout", 45*time.Second, "time limit for each compile")
	output := flag.String("out", "out", "directory in which each compile gets a unique result directory")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, *parallel, *timeout, *output); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, count int, timeout time.Duration, output string) error {
	if count < 1 || timeout <= 0 {
		return errors.New("parallel and timeout must be positive")
	}
	if err := checkDocker(ctx); err != nil {
		return err
	}
	if err := os.MkdirAll(output, 0700); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}
	results := make(chan error, count)
	for i := 1; i <= count; i++ {
		go func(job int) {
			start := time.Now()
			resultDir, err := compile(ctx, timeout, output)
			if err != nil {
				results <- fmt.Errorf("compile %d after %s: %w", job, time.Since(start).Round(time.Millisecond), err)
				return
			}
			fmt.Printf("compile %d passed in %s: %s\n", job, time.Since(start).Round(time.Millisecond), resultDir)
			results <- nil
		}(i)
	}
	var errs []error
	for range count {
		errs = append(errs, <-results)
	}
	return errors.Join(errs...)
}

type dockerInfo struct {
	OSType      string
	Runtimes    map[string]json.RawMessage
	MemoryLimit bool
	SwapLimit   bool
	CPUCfsQuota bool `json:"CpuCfsQuota"`
	PidsLimit   bool
}

func checkDocker(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	result, err := dockerOutput(ctx, "info", "--format", "{{json .}}")
	if err != nil {
		return fmt.Errorf("a local Linux Docker Engine with gVisor runsc is required: %w", err)
	}
	var info dockerInfo
	if err := json.Unmarshal(result, &info); err != nil {
		return fmt.Errorf("read Docker capability data: %w", err)
	}
	if _, ok := info.Runtimes["runsc"]; info.OSType != "linux" || !ok {
		return errors.New("Docker Engine must run on Linux and have the runsc runtime registered")
	}
	if !info.MemoryLimit || !info.SwapLimit || !info.CPUCfsQuota || !info.PidsLimit {
		return errors.New("Docker Engine must report support for memory, swap, CPU and PID limits")
	}
	if _, err := dockerOutput(ctx, "image", "inspect", "--format", "{{.Id}}", texLiveImage); err != nil {
		return fmt.Errorf("prepare the pinned image with docker pull %s: %w", texLiveImage, err)
	}
	return nil
}

func compile(ctx context.Context, timeout time.Duration, output string) (resultDir string, err error) {
	input, err := stageFixture()
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(input)

	createCtx, cancelCreate := context.WithTimeout(ctx, 15*time.Second)
	// Naming before creation also permits cleanup if the client times out during creation.
	container := filepath.Base(input)
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, cleanupErr := dockerOutput(cleanupCtx, "rm", "--force", container)
		if cleanupErr != nil && !strings.Contains(cleanupErr.Error(), "No such container") {
			err = errors.Join(err, fmt.Errorf("remove compile container: %w", cleanupErr))
		}
	}()

	_, err = dockerOutput(createCtx, "create",
		"--name="+container, "--pull=never", "--runtime=runsc", "--network=none", "--ipc=none",
		"--read-only", "--user=tex", "--cap-drop=ALL", "--security-opt=no-new-privileges",
		"--cpus=1", "--memory=512m", "--memory-swap=512m", "--pids-limit=64", "--log-driver=none",
		"--mount", "type=bind,source="+input+",target=/input,readonly",
		"--tmpfs", "/work:size=64m,mode=1777,nosuid,nodev,noexec",
		"--tmpfs", "/tmp:size=32m,mode=1777,nosuid,nodev,noexec",
		"--env", "TEXMFVAR=/work/texmf-var",
		"--env", "TEXMFCONFIG=/work/texmf-config",
		"--env", "XDG_CACHE_HOME=/work/cache",
		"--entrypoint", "/bin/sh", texLiveImage, "-c", compileScript,
	)
	cancelCreate()
	if err != nil {
		return "", fmt.Errorf("create compile container: %w", err)
	}

	runCtx, cancelRun := context.WithTimeout(ctx, timeout)
	defer cancelRun()
	stdout := cappedOutput{remaining: archiveLimit}
	stderr := cappedOutput{remaining: logLimit}
	cmd := exec.CommandContext(runCtx, "docker", "start", "--attach", container)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		if runCtx.Err() != nil {
			return "", fmt.Errorf("compile stopped: %w", runCtx.Err())
		}
		return "", fmt.Errorf("compile failed: %w\n%s", err, stderr.buffer.String())
	}
	if stdout.exceeded {
		return "", errors.New("compile artifact archive exceeded 2 MiB")
	}

	artifacts, err := readArtifacts(stdout.buffer.Bytes())
	if err != nil {
		return "", err
	}
	if err := checkArtifacts(artifacts); err != nil {
		return "", err
	}
	resultDir, err = os.MkdirTemp(output, "compile-")
	if err != nil {
		return "", err
	}
	for _, name := range artifactNames {
		if err := os.WriteFile(filepath.Join(resultDir, name), artifacts[name], 0600); err != nil {
			return "", errors.Join(err, os.RemoveAll(resultDir))
		}
	}
	return resultDir, nil
}

func stageFixture() (string, error) {
	input, err := os.MkdirTemp("", "syntrofic-tex-")
	if err != nil {
		return "", err
	}
	entries, err := fixture.ReadDir("fixture")
	if err != nil {
		return "", errors.Join(err, os.RemoveAll(input))
	}
	for _, entry := range entries {
		content, err := fixture.ReadFile("fixture/" + entry.Name())
		if err == nil {
			err = os.WriteFile(filepath.Join(input, entry.Name()), content, 0644)
		}
		if err != nil {
			return "", errors.Join(err, os.RemoveAll(input))
		}
	}
	// The image's tex user needs to traverse the read-only input bind mount.
	if err := os.Chmod(input, 0755); err != nil {
		return "", errors.Join(err, os.RemoveAll(input))
	}
	return input, nil
}

func dockerOutput(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.WaitDelay = 2 * time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("docker %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

type cappedOutput struct {
	buffer    bytes.Buffer
	remaining int
	exceeded  bool
}

func (output *cappedOutput) Write(data []byte) (int, error) {
	written := min(len(data), output.remaining)
	_, _ = output.buffer.Write(data[:written])
	output.remaining -= written
	output.exceeded = output.exceeded || written < len(data)
	// Drain the rest so that excess output cannot block the container or grow memory.
	return len(data), nil
}

func readArtifacts(bundle []byte) (map[string][]byte, error) {
	artifacts := make(map[string][]byte, len(artifactNames))
	for _, name := range artifactNames {
		artifacts[name] = nil
	}
	reader := tar.NewReader(bytes.NewReader(bundle))
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read compile archive: %w", err)
		}
		if old, ok := artifacts[header.Name]; !ok || old != nil || header.Typeflag != tar.TypeReg ||
			header.Size < 1 || header.Size > archiveLimit {
			return nil, fmt.Errorf("unexpected archive entry: %q", header.Name)
		}
		body, err := io.ReadAll(reader)
		if err != nil {
			return nil, fmt.Errorf("read artifact %s: %w", header.Name, err)
		}
		artifacts[header.Name] = body
	}
	for _, name := range artifactNames {
		if artifacts[name] == nil {
			return nil, fmt.Errorf("missing artifact: %s", name)
		}
	}
	return artifacts, nil
}

func checkArtifacts(artifacts map[string][]byte) error {
	if !bytes.HasPrefix(artifacts["paper.pdf"], []byte("%PDF-")) {
		return errors.New("paper.pdf is missing its PDF signature")
	}
	log := artifacts["paper.log"]
	if !bytes.Contains(log, []byte("Fandol")) ||
		bytes.Contains(log, []byte("Missing character:")) ||
		bytes.Contains(log, []byte("There were undefined references")) ||
		!bytes.Contains(artifacts["paper.bbl"], []byte(`\bibitem{lamport}`)) {
		return errors.New("expected Fandol fonts and a resolved bibliography")
	}
	syncMap, err := gzip.NewReader(bytes.NewReader(artifacts["paper.synctex.gz"]))
	if err != nil {
		return fmt.Errorf("read SyncTeX gzip header: %w", err)
	}
	defer syncMap.Close()
	content, err := io.ReadAll(io.LimitReader(syncMap, archiveLimit+1))
	if err != nil {
		return fmt.Errorf("read SyncTeX map: %w", err)
	}
	if len(content) > archiveLimit || !bytes.Contains(content, []byte("paper.tex")) {
		return errors.New("expected a bounded SyncTeX map for paper.tex")
	}
	if !bytes.Contains(artifacts["synctex-view.txt"], []byte("Page:1")) ||
		!bytes.Contains(artifacts["synctex-edit.txt"], []byte("paper.tex")) ||
		!bytes.Contains(artifacts["synctex-edit.txt"], []byte("Line:")) {
		return errors.New("expected a SyncTeX round trip between paper.tex and page 1")
	}
	return nil
}
