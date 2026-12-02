package texexec

import (
	"crypto/sha256"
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

type pngCache struct {
	mu      sync.Mutex
	content map[pngCacheKey][]byte
	order   []pngCacheKey
	size    int
}

func (c *pngCache) get(key pngCacheKey) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.content[key]
}

func (c *pngCache) put(key pngCacheKey, data []byte) {
	if len(data) > maxPNGCacheBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.content == nil {
		c.content = make(map[pngCacheKey][]byte)
	}
	if _, exists := c.content[key]; exists {
		return
	}
	for c.size+len(data) > maxPNGCacheBytes || len(c.order) >= maxPNGCacheEntries {
		oldest := c.order[0]
		c.order[0] = pngCacheKey{}
		c.order = c.order[1:]
		c.size -= len(c.content[oldest])
		delete(c.content, oldest)
	}
	c.content[key] = data
	c.order = append(c.order, key)
	c.size += len(data)
}
