package texexec

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const fontSeedScript = `set -eu
mkdir -p /work/p /fontseed
cat > /work/p/main.tex <<'EOF'
\documentclass[UTF8,fontset=fandol]{ctexart}
\begin{document}
中文预热 \textbf{粗体} \textit{斜体} $x+y=z$.
\end{document}
EOF
cd /work/p
TEXMFVAR=/fontseed lualatex -interaction=nonstopmode main.tex >/dev/null 2>&1 || true
chmod -R a+rX /fontseed/* 2>/dev/null || true
`

type fontCache struct {
	mu      sync.Mutex
	paths   map[string]string
	seedMu  map[string]*sync.Mutex
	warming map[string]bool
	wg      sync.WaitGroup
}

func fontCacheKey(image, user string) string {
	sum := sha256.Sum256([]byte(image + "\x00" + user))
	return hex.EncodeToString(sum[:8])
}

func fontCacheBaseDir() string {
	if custom := strings.TrimSpace(os.Getenv("SYNTROFIC_TEX_FONT_CACHE_DIR")); custom != "" {
		return custom
	}
	return filepath.Join(os.TempDir(), "syntrofic-tex-fontcache")
}

func (f *fontCache) lockForKey(key string) *sync.Mutex {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.seedMu == nil {
		f.seedMu = make(map[string]*sync.Mutex)
	}
	m := f.seedMu[key]
	if m == nil {
		m = &sync.Mutex{}
		f.seedMu[key] = m
	}
	return m
}

func (f *fontCache) getIfReady(image, user string) string {
	if os.Getenv("SYNTROFIC_TEX_DISABLE_FONT_CACHE") == "true" || image == "" {
		return ""
	}
	key := fontCacheKey(image, user)
	f.mu.Lock()
	cached := f.paths[key]
	f.mu.Unlock()
	if cached != "" {
		if _, err := os.Stat(filepath.Join(cached, ".ready")); err == nil {
			return cached
		}
	}
	candidate := filepath.Join(fontCacheBaseDir(), key)
	if _, err := os.Stat(filepath.Join(candidate, ".ready")); err == nil {
		f.mu.Lock()
		if f.paths == nil {
			f.paths = make(map[string]string)
		}
		f.paths[key] = candidate
		f.mu.Unlock()
		return candidate
	}
	return ""
}

func (f *fontCache) ensure(ctx context.Context, docker *dockerAPIClient, image, user string) string {
	if os.Getenv("SYNTROFIC_TEX_DISABLE_FONT_CACHE") == "true" || image == "" || docker == nil {
		return ""
	}
	if dir := f.getIfReady(image, user); dir != "" {
		return dir
	}
	key := fontCacheKey(image, user)
	mu := f.lockForKey(key)
	mu.Lock()
	defer mu.Unlock()

	if dir := f.getIfReady(image, user); dir != "" {
		return dir
	}

	base := fontCacheBaseDir()
	if err := os.MkdirAll(base, 0755); err != nil {
		return ""
	}
	seedDir, err := os.MkdirTemp(base, "seed-"+key+"-")
	if err != nil {
		return ""
	}
	defer os.RemoveAll(seedDir)
	if err := os.Chmod(seedDir, 0777); err != nil {
		return ""
	}

	seedCtx, cancel := context.WithTimeout(ctx, 150*time.Second)
	defer cancel()

	tier := tierForCompiler("lualatex")
	runtimeName, err := configuredSandboxRuntime()
	if err != nil {
		return ""
	}
	cfg := dockerContainerConfig{
		Image:           image,
		User:            user,
		Entrypoint:      []string{"/bin/sh", "-c"},
		Cmd:             []string{fontSeedScript},
		NetworkDisabled: true,
		Env:             []string{"TEXMFVAR=/work/texmf-var", "TEXMFCONFIG=/work/texmf-config", "XDG_CACHE_HOME=/work/cache"},
		HostConfig:      tier.hostConfigBase(runtimeName, []string{seedDir + ":/fontseed:rw"}, nil),
	}
	id, err := docker.createContainer(seedCtx, "", cfg)
	if err != nil {
		return ""
	}
	defer func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanCancel()
		_ = docker.removeContainer(cleanCtx, id)
	}()
	if err := docker.streamContainer(seedCtx, id, true, nil, io.Discard, io.Discard); err != nil {
		return ""
	}
	if !hasSeededLuaOTFCache(seedDir) {
		return ""
	}
	if err := os.WriteFile(filepath.Join(seedDir, ".ready"), []byte("ok\n"), 0644); err != nil {
		return ""
	}
	target := filepath.Join(base, key)
	_ = os.RemoveAll(target)
	if err := os.Rename(seedDir, target); err != nil {
		return ""
	}
	f.mu.Lock()
	if f.paths == nil {
		f.paths = make(map[string]string)
	}
	f.paths[key] = target
	f.mu.Unlock()
	return target
}

func hasSeededLuaOTFCache(seedDir string) bool {
	namesDir := filepath.Join(seedDir, "luatex-cache", "generic", "names")
	entries, err := os.ReadDir(namesDir)
	if err != nil || len(entries) == 0 {
		return false
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "luaotfload-names.") {
			return true
		}
	}
	return false
}

func (f *fontCache) warmupAsync(ctx context.Context, docker *dockerAPIClient, image, user string) {
	if os.Getenv("SYNTROFIC_TEX_DISABLE_FONT_CACHE") == "true" || image == "" || docker == nil {
		return
	}
	if f.getIfReady(image, user) != "" {
		return
	}
	key := fontCacheKey(image, user)
	f.mu.Lock()
	if f.warming == nil {
		f.warming = make(map[string]bool)
	}
	if f.warming[key] {
		f.mu.Unlock()
		return
	}
	f.warming[key] = true
	f.wg.Add(1)
	f.mu.Unlock()

	go func() {
		defer f.wg.Done()
		_ = f.ensure(ctx, docker, image, user)
	}()
}

func (f *fontCache) wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.wg.Wait()
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return errors.New("timed out waiting for font cache warmup")
	}
}
