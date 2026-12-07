// Package cache provides a small thread-safe TTL + LRU cache. Explorer asks
// for the same metadata many times while rendering a folder, and every
// uncached request is a round-trip to the SSH server - hence the short
// TTLs used by the file system.
package cache

import (
	"container/list"
	"sync"
	"time"
)

type entry[K comparable, V any] struct {
	key       K
	value     V
	expiresAt time.Time
}

// Cache is a fixed-size, thread-safe cache with time-based invalidation.
type Cache[K comparable, V any] struct {
	mu      sync.Mutex
	items   map[K]*list.Element
	order   *list.List
	ttl     time.Duration
	maxSize int
}

// New creates a cache. A non-positive ttl or maxSize disables expiry or
// eviction respectively.
func New[K comparable, V any](ttl time.Duration, maxSize int) *Cache[K, V] {
	return &Cache[K, V]{
		items:   make(map[K]*list.Element),
		order:   list.New(),
		ttl:     ttl,
		maxSize: maxSize,
	}
}

// Get returns the value for key if it is present and not expired.
func (c *Cache[K, V]) Get(key K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	var zero V
	element, ok := c.items[key]
	if !ok {
		return zero, false
	}

	item := element.Value.(*entry[K, V])
	if c.ttl > 0 && time.Now().After(item.expiresAt) {
		c.removeElement(element)
		return zero, false
	}

	c.order.MoveToFront(element)
	return item.value, true
}

// Put inserts or updates a value.
func (c *Cache[K, V]) Put(key K, value V) {
	c.mu.Lock()
	defer c.mu.Unlock()

	expiresAt := time.Time{}
	if c.ttl > 0 {
		expiresAt = time.Now().Add(c.ttl)
	}

	if element, ok := c.items[key]; ok {
		item := element.Value.(*entry[K, V])
		item.value = value
		item.expiresAt = expiresAt
		c.order.MoveToFront(element)
		return
	}

	element := c.order.PushFront(&entry[K, V]{key: key, value: value, expiresAt: expiresAt})
	c.items[key] = element

	if c.maxSize > 0 {
		for len(c.items) > c.maxSize {
			c.removeElement(c.order.Back())
		}
	}
}

// Erase removes a single key.
func (c *Cache[K, V]) Erase(key K) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if element, ok := c.items[key]; ok {
		c.removeElement(element)
	}
}

// Purge removes every entry.
func (c *Cache[K, V]) Purge() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.items = make(map[K]*list.Element)
	c.order.Init()
}

func (c *Cache[K, V]) removeElement(element *list.Element) {
	if element == nil {
		return
	}
	item := element.Value.(*entry[K, V])
	delete(c.items, item.key)
	c.order.Remove(element)
}
