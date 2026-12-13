package texexec

import (
	"context"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const compileStandbyCmd = `set -eu
mkdir -p /work/project /work/result
if [ -d /fontcache ]; then
  mkdir -p /work/texmf-var && cp -a /fontcache/. /work/texmf-var/ 2>/dev/null || true
fi
if command -v timeout >/dev/null 2>&1; then
  timeout 600 tar -xf - -C /work
else
  tar -xf - -C /work
fi
exec /bin/sh /work/.compile.sh`

type sandboxSpec struct {
	image        string
	user         string
	tier         sandboxTier
	fontCacheDir string
}

type standbyContainer struct {
	id        string
	spec      sandboxSpec
	createdAt time.Time
}

type sandboxPool struct {
	mu      sync.Mutex
	closed  bool
	idle    *standbyContainer
	warming bool
	wg      sync.WaitGroup
}

func desiredWarmPoolSize() int {
	raw := strings.TrimSpace(os.Getenv("SYNTROFIC_TEX_WARM_POOL_SIZE"))
	if raw == "" {
		return 1
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func (s sandboxSpec) containerConfig() dockerContainerConfig {
	var binds []string
	if s.fontCacheDir != "" {
		binds = []string{s.fontCacheDir + ":/fontcache:ro"}
	}
	return dockerContainerConfig{
		Image:           s.image,
		User:            s.user,
		OpenStdin:       true,
		StdinOnce:       true,
		AttachStdin:     true,
		AttachStdout:    true,
		AttachStderr:    true,
		Entrypoint:      []string{"/bin/sh", "-c"},
		Cmd:             []string{compileStandbyCmd},
		Env:             []string{"TEXMFVAR=/work/texmf-var", "TEXMFCONFIG=/work/texmf-config", "XDG_CACHE_HOME=/work/cache"},
		NetworkDisabled: true,
		HostConfig:      s.tier.hostConfigBase(binds, nil),
	}
}

func (p *sandboxPool) acquire(ctx context.Context, baseCtx context.Context, docker *dockerAPIClient, spec sandboxSpec) (string, bool, error) {
	if desiredWarmPoolSize() > 0 {
		p.mu.Lock()
		var standby *standbyContainer
		if !p.closed && p.idle != nil {
			standby = p.idle
			p.idle = nil
		}
		p.mu.Unlock()

		if standby != nil {
			if standby.spec == spec && time.Since(standby.createdAt) < 8*time.Minute && docker.containerRunning(ctx, standby.id) {
				p.replenishAsync(baseCtx, docker, spec)
				return standby.id, true, nil
			}
			p.removeAsync(docker, standby.id)
		}
	}

	createCtx, cancelCreate := context.WithTimeout(ctx, 15*time.Second)
	id, err := docker.createContainer(createCtx, "", spec.containerConfig())
	cancelCreate()
	if err != nil {
		return "", false, err
	}
	p.replenishAsync(baseCtx, docker, spec)
	return id, false, nil
}

func (p *sandboxPool) replenishAsync(baseCtx context.Context, docker *dockerAPIClient, spec sandboxSpec) {
	if desiredWarmPoolSize() <= 0 || docker == nil || spec.image == "" {
		return
	}
	p.mu.Lock()
	if p.closed || p.warming || p.idle != nil {
		p.mu.Unlock()
		return
	}
	p.warming = true
	p.wg.Add(1)
	p.mu.Unlock()

	go func() {
		defer p.wg.Done()
		defer func() {
			p.mu.Lock()
			p.warming = false
			p.mu.Unlock()
		}()
		warmCtx, cancel := context.WithTimeout(baseCtx, 20*time.Second)
		defer cancel()
		id, err := docker.createContainer(warmCtx, "", spec.containerConfig())
		if err != nil {
			return
		}
		if err := docker.startContainer(warmCtx, id); err != nil {
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = docker.removeContainer(cleanCtx, id)
			cleanCancel()
			return
		}
		p.mu.Lock()
		if p.closed || p.idle != nil {
			p.mu.Unlock()
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = docker.removeContainer(cleanCtx, id)
			cleanCancel()
			return
		}
		p.idle = &standbyContainer{id: id, spec: spec, createdAt: time.Now()}
		p.mu.Unlock()
	}()
}

func (p *sandboxPool) removeAsync(docker *dockerAPIClient, id string) {
	if docker == nil || id == "" {
		return
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = docker.removeContainer(cleanCtx, id)
		cancel()
	}()
}

func (p *sandboxPool) close(ctx context.Context, docker *dockerAPIClient) {
	p.mu.Lock()
	p.closed = true
	standby := p.idle
	p.idle = nil
	p.mu.Unlock()

	if standby != nil && docker != nil {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = docker.removeContainer(cleanCtx, standby.id)
		cancel()
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		p.wg.Wait()
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}

	p.mu.Lock()
	extra := p.idle
	p.idle = nil
	p.mu.Unlock()
	if extra != nil && docker != nil {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = docker.removeContainer(cleanCtx, extra.id)
		cancel()
	}
}
