package texexec

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sync"
)

const (
	maxPNGCacheBytes   = 64 << 20
	maxPNGCacheEntries = 1024
)

type pngCacheKey struct {
	project, converter string
	source             [sha256.Size]byte
}

func (k pngCacheKey) storageID() string {
	digest := sha256.New()
	digest.Write([]byte(k.converter))
	digest.Write([]byte{0})
	digest.Write(k.source[:])
	return hex.EncodeToString(digest.Sum(nil))
}

type pngCache struct {
	mu    sync.Mutex
	dir   string
	sizes map[string]int
	order []string
	size  int
}

func (c *pngCache) has(key pngCacheKey) bool {
	id := key.storageID()
	c.mu.Lock()
	dir := c.dir
	_, ok := c.sizes[id]
	c.mu.Unlock()
	if !ok || dir == "" {
		return false
	}
	if _, err := os.Stat(filepath.Join(dir, id)); err != nil {
		return false
	}
	return true
}

func (c *pngCache) get(key pngCacheKey) []byte {
	id := key.storageID()
	c.mu.Lock()
	dir := c.dir
	_, ok := c.sizes[id]
	c.mu.Unlock()
	if !ok || dir == "" {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(dir, id))
	if err != nil {
		c.mu.Lock()
		if sz, exists := c.sizes[id]; exists {
			delete(c.sizes, id)
			c.size -= sz
		}
		c.mu.Unlock()
		return nil
	}
	return data
}

func (c *pngCache) put(key pngCacheKey, data []byte) {
	if len(data) == 0 || len(data) > maxPNGCacheBytes {
		return
	}
	id := key.storageID()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sizes == nil {
		c.sizes = make(map[string]int)
	}
	if _, exists := c.sizes[id]; exists {
		return
	}
	if c.dir == "" {
		dir, err := os.MkdirTemp("", "syntrofic-tex-pngcache-")
		if err != nil {
			return
		}
		c.dir = dir
	}
	for c.size+len(data) > maxPNGCacheBytes || len(c.order) >= maxPNGCacheEntries {
		oldest := c.order[0]
		c.order[0] = ""
		c.order = c.order[1:]
		if sz, ok := c.sizes[oldest]; ok {
			c.size -= sz
			delete(c.sizes, oldest)
			_ = os.Remove(filepath.Join(c.dir, oldest))
		}
	}
	if err := os.WriteFile(filepath.Join(c.dir, id), data, 0600); err != nil {
		return
	}
	c.sizes[id] = len(data)
	c.order = append(c.order, id)
	c.size += len(data)
}

func (c *pngCache) close() {
	c.mu.Lock()
	dir := c.dir
	c.dir = ""
	c.sizes = nil
	c.order = nil
	c.size = 0
	c.mu.Unlock()
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}
