package cache

import (
	"testing"
	"time"
)

func TestBytesCachePutGet(t *testing.T) {
	c := NewBytes(1024, 10, time.Minute)
	c.Put("/a.txt", []byte("hello"))
	got, ok := c.Get("/a.txt")
	if !ok || string(got) != "hello" {
		t.Fatalf("Get = %q, %v", got, ok)
	}
	if _, ok := c.Get("/missing"); ok {
		t.Fatal("missing key reported present")
	}
	entries, bytes, hits, misses := c.Stats()
	if entries != 1 || bytes != 5 || hits != 1 || misses != 1 {
		t.Fatalf("stats = entries %d bytes %d hits %d misses %d", entries, bytes, hits, misses)
	}
}

func TestBytesCacheEvictsByBytesLRU(t *testing.T) {
	c := NewBytes(10, 100, time.Minute)
	c.Put("/a", []byte("12345")) // 5 bytes
	c.Put("/b", []byte("12345")) // 5 bytes, total 10
	c.Put("/c", []byte("12345")) // total would be 15 -> evict LRU (/a)
	if _, ok := c.Get("/a"); ok {
		t.Fatal("/a should have been evicted")
	}
	if _, ok := c.Get("/c"); !ok {
		t.Fatal("/c should be present")
	}
	// Touch /b so it becomes most-recently-used, then add /d:
	// the victim must now be /c, not /b.
	if _, ok := c.Get("/b"); !ok {
		t.Fatal("/b missing before touch")
	}
	c.Put("/d", []byte("12345"))
	if _, ok := c.Get("/c"); ok {
		t.Fatal("/c should have been evicted after /b was touched")
	}
	if _, ok := c.Get("/b"); !ok {
		t.Fatal("/b should survive")
	}
}

func TestBytesCacheEvictsByEntries(t *testing.T) {
	c := NewBytes(1<<30, 2, time.Minute)
	c.Put("/a", []byte{})
	c.Put("/b", []byte{})
	c.Put("/c", []byte{})
	if _, ok := c.Get("/a"); ok {
		t.Fatal("/a should have been evicted by entry bound")
	}
}

func TestBytesCacheRejectsOversizeAndExpires(t *testing.T) {
	c := NewBytes(4, 10, 5*time.Millisecond)
	c.Put("/big", []byte("12345")) // larger than the whole cache
	if _, ok := c.Get("/big"); ok {
		t.Fatal("oversize entry was stored")
	}
	c.Put("/small", []byte("12"))
	if _, ok := c.Get("/small"); !ok {
		t.Fatal("/small missing")
	}
	time.Sleep(20 * time.Millisecond)
	if _, ok := c.Get("/small"); ok {
		t.Fatal("expired entry still served")
	}
}

func TestBytesCacheEraseAndReplace(t *testing.T) {
	c := NewBytes(100, 10, time.Minute)
	c.Put("/a", []byte("123"))
	c.Put("/a", []byte("12345")) // replace: total must be 5, not 8
	if _, bytes, _, _ := c.Stats(); bytes != 5 {
		t.Fatalf("bytes after replace = %d, want 5", bytes)
	}
	c.Erase("/a")
	if _, ok := c.Get("/a"); ok {
		t.Fatal("erased entry still served")
	}
}
