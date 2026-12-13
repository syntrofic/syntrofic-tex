package texexec

import (
	"context"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const sessionIdleCmd = `set -eu
mkdir -p /work/project /work/result /work/texmf-var /work/texmf-config /work/cache
exec sleep 86400`

const (
	defaultSessionPoolSize = 4
	defaultSessionIdleTTL  = 90 * time.Second
	sessionMaxLifetime     = 15 * time.Minute
	sessionReapInterval    = 15 * time.Second
)

type sandboxSpec struct {
	image        string
	user         string
	runtime      string
	tier         sandboxTier
	fontCacheDir string
}

type standbyContainer struct {
	id        string
	spec      sandboxSpec
	createdAt time.Time
}

type syncedFileMeta struct {
	sha256 [32]byte
	size   int
}

type projectSession struct {
	id           string
	projectID    string
	spec         sandboxSpec
	createdAt    time.Time
	lastUsed     time.Time
	inUse        bool
	syncedFiles  map[string]syncedFileMeta
	auxOwnerKey  string
	auxReady     bool
	preambleHash string
	preambleUses int
}

type sandboxPool struct {
	mu         sync.Mutex
	closed     bool
	idle       *standbyContainer
	warming    bool
	sessions   map[string]*projectSession
	stopReaper chan struct{}
	wg         sync.WaitGroup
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

func desiredSessionPoolSize() int {
	raw := strings.TrimSpace(os.Getenv("SYNTROFIC_TEX_SESSION_POOL_SIZE"))
	if raw == "" {
		return defaultSessionPoolSize
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func sessionIdleTTL() time.Duration {
	seconds := envPositiveInt64("SYNTROFIC_TEX_SESSION_IDLE_SECONDS", int64(defaultSessionIdleTTL/time.Second))
	return time.Duration(seconds) * time.Second
}

func (s sandboxSpec) containerConfig() dockerContainerConfig {
	var binds []string
	env := []string{
		"TEXMFVAR=/work/texmf-var",
		"TEXMFCONFIG=/work/texmf-config",
		"XDG_CACHE_HOME=/work/cache",
	}
	if s.fontCacheDir != "" {
		binds = []string{s.fontCacheDir + ":/fontcache:ro"}
		env = append(env, "TEXMFCACHE=/fontcache:/work/texmf-var", "TEXMFSYSVAR=/fontcache")
	}
	return dockerContainerConfig{
		Image:           s.image,
		User:            s.user,
		Entrypoint:      []string{"/bin/sh", "-c"},
		Cmd:             []string{sessionIdleCmd},
		Env:             env,
		NetworkDisabled: true,
		HostConfig:      s.tier.hostConfigBase(s.runtime, binds, nil),
	}
}

type acquiredSandbox struct {
	session     *projectSession
	containerID string
	wasWarm     bool
	ephemeral   bool
}

// acquireSession acquires a container dedicated exclusively to projectID (or an
// ephemeral container when projectID is empty, pooling is disabled, or another
// build for the same project is already executing). Containers are never shared
// across distinct projects.
func (p *sandboxPool) acquireSession(ctx context.Context, baseCtx context.Context, docker *dockerAPIClient, projectID string, spec sandboxSpec) (acquiredSandbox, func(bool), error) {
	maxSessions := desiredSessionPoolSize()
	if projectID != "" && maxSessions > 0 {
		p.mu.Lock()
		var existing *projectSession
		if !p.closed && p.sessions != nil {
			existing = p.sessions[projectID]
			if existing != nil {
				if existing.inUse {
					existing = nil // concurrent build for same project uses an isolated ephemeral container
				} else {
					existing.inUse = true
					existing.lastUsed = time.Now()
				}
			}
		}
		p.mu.Unlock()

		if existing != nil {
			if existing.spec == spec && time.Since(existing.createdAt) < sessionMaxLifetime && docker.containerRunning(ctx, existing.id) {
				return acquiredSandbox{
					session:     existing,
					containerID: existing.id,
					wasWarm:     true,
				}, p.releaseSessionFn(docker, existing), nil
			}
			p.mu.Lock()
			if p.sessions != nil && p.sessions[projectID] == existing {
				delete(p.sessions, projectID)
			}
			p.mu.Unlock()
			p.removeAsync(docker, existing.id)
		}
	}

	containerID, wasWarm, err := p.claimStandbyOrCreate(ctx, baseCtx, docker, spec)
	if err != nil {
		return acquiredSandbox{}, nil, err
	}

	if projectID != "" && maxSessions > 0 {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			p.removeSync(docker, containerID)
			return acquiredSandbox{}, nil, context.Canceled
		}
		if p.sessions == nil {
			p.sessions = make(map[string]*projectSession)
		}
		if p.sessions[projectID] == nil {
			var evictedID string
			if len(p.sessions) >= maxSessions {
				evictedID = p.evictOldestIdleLocked()
			}
			sess := &projectSession{
				id:          containerID,
				projectID:   projectID,
				spec:        spec,
				createdAt:   time.Now(),
				lastUsed:    time.Now(),
				inUse:       true,
				syncedFiles: make(map[string]syncedFileMeta),
			}
			p.sessions[projectID] = sess
			p.ensureReaperLocked(baseCtx, docker)
			p.mu.Unlock()
			if evictedID != "" {
				p.removeAsync(docker, evictedID)
			}
			return acquiredSandbox{
				session:     sess,
				containerID: containerID,
				wasWarm:     wasWarm,
			}, p.releaseSessionFn(docker, sess), nil
		}
		p.mu.Unlock()
	}

	return acquiredSandbox{
		containerID: containerID,
		wasWarm:     wasWarm,
		ephemeral:   true,
	}, p.releaseEphemeralFn(docker, containerID), nil
}

func (p *sandboxPool) releaseSessionFn(docker *dockerAPIClient, sess *projectSession) func(bool) {
	return func(poisoned bool) {
		removeNow := poisoned
		p.mu.Lock()
		if p.closed || poisoned {
			if p.sessions != nil && p.sessions[sess.projectID] == sess {
				delete(p.sessions, sess.projectID)
			}
			removeNow = true
		} else {
			sess.inUse = false
			sess.lastUsed = time.Now()
		}
		p.mu.Unlock()

		if removeNow {
			if poisoned {
				p.removeSync(docker, sess.id)
			} else {
				p.removeAsync(docker, sess.id)
			}
		}
	}
}

func (p *sandboxPool) releaseEphemeralFn(docker *dockerAPIClient, id string) func(bool) {
	return func(poisoned bool) {
		if poisoned {
			p.removeSync(docker, id)
		} else {
			p.removeAsync(docker, id)
		}
	}
}

func (p *sandboxPool) evictOldestIdleLocked() string {
	var oldest *projectSession
	for _, s := range p.sessions {
		if s.inUse {
			continue
		}
		if oldest == nil || s.lastUsed.Before(oldest.lastUsed) {
			oldest = s
		}
	}
	if oldest == nil {
		return ""
	}
	delete(p.sessions, oldest.projectID)
	return oldest.id
}

func (p *sandboxPool) evictOneIdle(docker *dockerAPIClient) bool {
	if docker == nil {
		return false
	}
	p.mu.Lock()
	target := p.evictOldestIdleLocked()
	if target == "" && p.idle != nil {
		target = p.idle.id
		p.idle = nil
	}
	p.mu.Unlock()
	if target == "" {
		return false
	}
	p.removeSync(docker, target)
	return true
}

func (p *sandboxPool) ensureReaperLocked(baseCtx context.Context, docker *dockerAPIClient) {
	if p.stopReaper != nil || p.closed {
		return
	}
	stopCh := make(chan struct{})
	p.stopReaper = stopCh
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		ticker := time.NewTicker(sessionReapInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-baseCtx.Done():
				return
			case <-ticker.C:
				p.reapExpired(docker)
			}
		}
	}()
}

func (p *sandboxPool) reapExpired(docker *dockerAPIClient) {
	idleTTL := sessionIdleTTL()
	now := time.Now()
	var expired []string
	p.mu.Lock()
	for projectID, sess := range p.sessions {
		if sess.inUse {
			continue
		}
		if now.Sub(sess.lastUsed) >= idleTTL || now.Sub(sess.createdAt) >= sessionMaxLifetime {
			expired = append(expired, sess.id)
			delete(p.sessions, projectID)
		}
	}
	p.mu.Unlock()
	for _, id := range expired {
		p.removeAsync(docker, id)
	}
}

func (p *sandboxPool) claimStandbyOrCreate(ctx context.Context, baseCtx context.Context, docker *dockerAPIClient, spec sandboxSpec) (string, bool, error) {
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
	startCtx, cancelStart := context.WithTimeout(ctx, 15*time.Second)
	err = docker.startContainer(startCtx, id)
	cancelStart()
	if err != nil {
		p.removeSync(docker, id)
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
			p.removeSync(docker, id)
			return
		}
		p.mu.Lock()
		if p.closed || p.idle != nil {
			p.mu.Unlock()
			p.removeSync(docker, id)
			return
		}
		p.idle = &standbyContainer{id: id, spec: spec, createdAt: time.Now()}
		p.mu.Unlock()
	}()
}

func (p *sandboxPool) removeSync(docker *dockerAPIClient, id string) {
	if docker == nil || id == "" {
		return
	}
	cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	_ = docker.removeContainer(cleanCtx, id)
	cancel()
}

func (p *sandboxPool) removeAsync(docker *dockerAPIClient, id string) {
	if docker == nil || id == "" {
		return
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		p.removeSync(docker, id)
	}()
}

func (p *sandboxPool) close(ctx context.Context, docker *dockerAPIClient) {
	p.mu.Lock()
	p.closed = true
	standby := p.idle
	p.idle = nil
	var sessionIDs []string
	for _, s := range p.sessions {
		sessionIDs = append(sessionIDs, s.id)
	}
	p.sessions = nil
	if p.stopReaper != nil {
		close(p.stopReaper)
		p.stopReaper = nil
	}
	p.mu.Unlock()

	if docker != nil {
		if standby != nil {
			p.removeSync(docker, standby.id)
		}
		for _, id := range sessionIDs {
			p.removeSync(docker, id)
		}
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
	for _, s := range p.sessions {
		sessionIDs = append(sessionIDs, s.id)
	}
	p.sessions = nil
	p.mu.Unlock()
	if extra != nil && docker != nil {
		p.removeSync(docker, extra.id)
	}
}
