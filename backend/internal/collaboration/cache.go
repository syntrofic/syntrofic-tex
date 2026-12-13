package collaboration

import (
	"container/list"
	"sync"
	"time"
)

const (
	maxCachedDocs    = 256
	cachedDocIdleTTL = 60 * time.Second
)

type cachedDoc struct {
	version    int64
	lastSeq    int64
	rowCount   int
	totalBytes int
	state      []byte
	touchedAt  time.Time
}

type cacheEntry struct {
	key documentKey
	doc cachedDoc
}

type docCache struct {
	mu      sync.Mutex
	entries map[documentKey]*list.Element
	lru     *list.List
}

func newDocCache() *docCache {
	return &docCache{
		entries: make(map[documentKey]*list.Element, 64),
		lru:     list.New(),
	}
}

func (s *Store) cache() *docCache {
	s.cacheOnce.Do(func() {
		if s.docs == nil {
			s.docs = newDocCache()
		}
	})
	return s.docs
}

func (s *Store) getCached(key documentKey) (cachedDoc, bool) {
	c := s.cache()
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[key]
	if !ok {
		return cachedDoc{}, false
	}
	entry := elem.Value.(*cacheEntry)
	if time.Since(entry.doc.touchedAt) > cachedDocIdleTTL {
		delete(c.entries, key)
		c.lru.Remove(elem)
		return cachedDoc{}, false
	}
	entry.doc.touchedAt = time.Now()
	c.lru.MoveToFront(elem)
	out := entry.doc
	out.state = append([]byte(nil), entry.doc.state...)
	return out, true
}

func (s *Store) putCached(key documentKey, doc cachedDoc) {
	if len(doc.state) == 0 || doc.rowCount <= 0 {
		return
	}
	doc.state = append([]byte(nil), doc.state...)
	doc.touchedAt = time.Now()

	c := s.cache()
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		elem.Value.(*cacheEntry).doc = doc
		c.lru.MoveToFront(elem)
		return
	}
	for len(c.entries) >= maxCachedDocs {
		tail := c.lru.Back()
		if tail == nil {
			break
		}
		evicted := tail.Value.(*cacheEntry)
		delete(c.entries, evicted.key)
		c.lru.Remove(tail)
	}
	elem := c.lru.PushFront(&cacheEntry{key: key, doc: doc})
	c.entries[key] = elem
}

func (s *Store) evictCached(key documentKey) {
	c := s.cache()
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		delete(c.entries, key)
		c.lru.Remove(elem)
	}
}
