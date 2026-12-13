package texexec

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

func configuredSandboxRuntime() (string, error) {
	switch runtime := strings.TrimSpace(os.Getenv("SYNTROFIC_TEX_SANDBOX_RUNTIME")); runtime {
	case "", "runsc":
		return "runsc", nil
	case "runc":
		if os.Getenv("SYNTROFIC_TEX_ALLOW_UNSANDBOXED_RUNC") != "true" {
			return "", errors.New("runc runtime requires SYNTROFIC_TEX_ALLOW_UNSANDBOXED_RUNC=true")
		}
		return "runc", nil
	default:
		return "", fmt.Errorf("unsupported SYNTROFIC_TEX_SANDBOX_RUNTIME %q", runtime)
	}
}

type sandboxTier struct {
	name       string
	memoryMB   int64
	nanoCPUs   int64
	pidsLimit  int64
	workSizeMB int64
	tmpSizeMB  int64
	workingMB  int64
}

func tierForCompiler(compiler string) sandboxTier {
	switch compiler {
	case "xelatex", "lualatex":
		return sandboxTier{
			name:       "heavy",
			memoryMB:   envPositiveInt64("SYNTROFIC_TEX_SANDBOX_HEAVY_MEMORY_MB", 768),
			nanoCPUs:   1_000_000_000,
			pidsLimit:  128,
			workSizeMB: 192,
			tmpSizeMB:  32,
			workingMB:  224,
		}
	default:
		return sandboxTier{
			name:       "standard",
			memoryMB:   envPositiveInt64("SYNTROFIC_TEX_SANDBOX_MEMORY_MB", 512),
			nanoCPUs:   1_000_000_000,
			pidsLimit:  128,
			workSizeMB: 192,
			tmpSizeMB:  32,
			workingMB:  128,
		}
	}
}

func tierLightTool() sandboxTier {
	return sandboxTier{
		name:       "light",
		memoryMB:   192,
		nanoCPUs:   500_000_000,
		pidsLimit:  64,
		workSizeMB: 32,
		tmpSizeMB:  16,
		workingMB:  64,
	}
}

func tierPythonTool() sandboxTier {
	return sandboxTier{
		name:       "python",
		memoryMB:   envPositiveInt64("SYNTROFIC_TEX_SANDBOX_HEAVY_MEMORY_MB", 768),
		nanoCPUs:   1_000_000_000,
		pidsLimit:  128,
		workSizeMB: 192,
		tmpSizeMB:  32,
		workingMB:  224,
	}
}

func (t sandboxTier) hostConfigBase(runtime string, binds []string, extraTmpfs map[string]string) dockerHostConfig {
	if runtime == "" {
		if configured, err := configuredSandboxRuntime(); err == nil {
			runtime = configured
		} else {
			runtime = "runsc"
		}
	}
	tmpfs := map[string]string{
		"/work": fmt.Sprintf("rw,nosuid,nodev,noexec,size=%dm,mode=1777", t.workSizeMB),
		"/tmp":  fmt.Sprintf("rw,nosuid,nodev,noexec,size=%dm,mode=1777", t.tmpSizeMB),
	}
	for k, v := range extraTmpfs {
		tmpfs[k] = v
	}
	mem := t.memoryMB * 1024 * 1024
	return dockerHostConfig{
		Runtime:        runtime,
		NetworkMode:    "none",
		IpcMode:        "none",
		ReadonlyRootfs: true,
		CapDrop:        []string{"ALL"},
		SecurityOpt:    []string{"no-new-privileges"},
		NanoCpus:       t.nanoCPUs,
		Memory:         mem,
		MemorySwap:     mem,
		PidsLimit:      t.pidsLimit,
		LogConfig:      &dockerLogConfig{Type: "none"},
		Binds:          binds,
		Tmpfs:          tmpfs,
	}
}

type memoryGate struct {
	mu      sync.Mutex
	active  int
	waiters map[chan struct{}]struct{}
	readMB  func() int64
}

func (g *memoryGate) acquire(ctx context.Context, tier sandboxTier, evict func() bool) (func(), error) {
	minFree := envPositiveInt64("SYNTROFIC_TEX_MIN_FREE_MEMORY_MB", 256)
	readMem := g.readMB
	if readMem == nil {
		readMem = readMemAvailableMB
	}
	var ch chan struct{}
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
		if ch != nil {
			g.mu.Lock()
			delete(g.waiters, ch)
			g.mu.Unlock()
		}
	}()

	for {
		g.mu.Lock()
		admit := g.active == 0
		if !admit {
			avail := readMem()
			if avail >= 0 && avail < minFree+tier.workingMB && evict != nil {
				g.mu.Unlock()
				if evict() {
					avail = readMem()
				}
				g.mu.Lock()
			}
			admit = g.active == 0 || avail < 0 || avail >= minFree+tier.workingMB
		}
		if admit {
			g.active++
			g.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					g.mu.Lock()
					g.active--
					for w := range g.waiters {
						select {
						case w <- struct{}{}:
						default:
						}
					}
					g.mu.Unlock()
				})
			}, nil
		}
		if ch == nil {
			if g.waiters == nil {
				g.waiters = make(map[chan struct{}]struct{})
			}
			ch = make(chan struct{}, 1)
			g.waiters[ch] = struct{}{}
		}
		g.mu.Unlock()

		if timer == nil {
			timer = time.NewTimer(150 * time.Millisecond)
		} else {
			timer.Reset(150 * time.Millisecond)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ch:
		case <-timer.C:
		}
	}
}

func readMemAvailableMB() int64 {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return -1
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "MemAvailable:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return -1
		}
		kb, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return -1
		}
		return kb / 1024
	}
	return -1
}

func envPositiveInt64(name string, fallback int64) int64 {
	raw := os.Getenv(name)
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		return fallback
	}
	return v
}
