package cache

import (
	"container/list"
	"sync"
	"sync/atomic"
	"time"
)

// BytesCache is a thread-safe TTL + LRU cache for file contents, bounded
// both by total bytes and by the number of entries (a byte bound alone
// would let an unbounded number of empty/small files accumulate).
// The returned slices must not be mutated by callers.
type BytesCache struct {
	mu         sync.Mutex
	items      map[string]*list.Element
	order      *list.List
	ttl        time.Duration
	maxBytes   int64
	maxEntries int
	total      int64

	hits   atomic.Int64
	misses atomic.Int64
}

type bytesEntry struct {
	key       string
	data      []byte
	expiresAt time.Time
}

// NewBytes creates a content cache holding at most maxBytes of data across
// at most maxEntries files. A non-positive value disables that bound.
func NewBytes(maxBytes int64, maxEntries int, ttl time.Duration) *BytesCache {
	return &BytesCache{
		items:      make(map[string]*list.Element),
		order:      list.New(),
		ttl:        ttl,
		maxBytes:   maxBytes,
		maxEntries: maxEntries,
	}
}

// Get returns the cached content for key.
func (c *BytesCache) Get(key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	element, ok := c.items[key]
	if !ok {
		c.misses.Add(1)
		return nil, false
	}
	item := element.Value.(*bytesEntry)
	if c.ttl > 0 && time.Now().After(item.expiresAt) {
		c.removeElement(element)
		c.misses.Add(1)
		return nil, false
	}
	c.order.MoveToFront(element)
	c.hits.Add(1)
	return item.data, true
}

// Put caches data under key, evicting least-recently-used entries until
// both bounds hold again. Data larger than the byte bound is not stored.
func (c *BytesCache) Put(key string, data []byte) {
	if c.maxBytes > 0 && int64(len(data)) > c.maxBytes {
		return
	}

	expiresAt := time.Time{}
	if c.ttl > 0 {
		expiresAt = time.Now().Add(c.ttl)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if element, ok := c.items[key]; ok {
		item := element.Value.(*bytesEntry)
		c.total -= int64(len(item.data))
		item.data = data
		item.expiresAt = expiresAt
		c.order.MoveToFront(element)
	} else {
		element := c.order.PushFront(&bytesEntry{key: key, data: data, expiresAt: expiresAt})
		c.items[key] = element
	}
	c.total += int64(len(data))

	for c.order.Len() > 0 && ((c.maxBytes > 0 && c.total > c.maxBytes) ||
		(c.maxEntries > 0 && len(c.items) > c.maxEntries)) {
		c.removeElement(c.order.Back())
	}
}

// Erase removes a single key.
func (c *BytesCache) Erase(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if element, ok := c.items[key]; ok {
		c.removeElement(element)
	}
}

// Purge removes every entry.
func (c *BytesCache) Purge() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items = make(map[string]*list.Element)
	c.order.Init()
	c.total = 0
}

// Stats returns entry/byte counts and hit/miss counters, for logging.
func (c *BytesCache) Stats() (entries int, bytes int64, hits, misses int64) {
	c.mu.Lock()
	entries = len(c.items)
	bytes = c.total
	c.mu.Unlock()
	return entries, bytes, c.hits.Load(), c.misses.Load()
}

func (c *BytesCache) removeElement(element *list.Element) {
	if element == nil {
		return
	}
	item := element.Value.(*bytesEntry)
	delete(c.items, item.key)
	c.total -= int64(len(item.data))
	c.order.Remove(element)
}
