package cache

import (
	"testing"
	"time"
)

func TestPutGet(t *testing.T) {
	c := New[string, int](time.Minute, 4)
	c.Put("a", 1)

	if got, ok := c.Get("a"); !ok || got != 1 {
		t.Fatalf("Get(a) = %d, %v; want 1, true", got, ok)
	}
	if _, ok := c.Get("missing"); ok {
		t.Fatal("Get(missing) unexpectedly hit")
	}
}

func TestExpiry(t *testing.T) {
	c := New[string, int](20*time.Millisecond, 4)
	c.Put("a", 1)
	time.Sleep(40 * time.Millisecond)

	if _, ok := c.Get("a"); ok {
		t.Fatal("expired entry was returned")
	}
}

func TestLRUEviction(t *testing.T) {
	c := New[string, int](time.Minute, 2)
	c.Put("a", 1)
	c.Put("b", 2)
	if _, ok := c.Get("a"); !ok { // a becomes most recently used
		t.Fatal("expected a to be cached")
	}
	c.Put("c", 3) // b is least recently used

	if _, ok := c.Get("b"); ok {
		t.Fatal("expected b to be evicted")
	}
	if _, ok := c.Get("a"); !ok {
		t.Fatal("expected a to remain cached")
	}
	if _, ok := c.Get("c"); !ok {
		t.Fatal("expected c to be cached")
	}
}

func TestErase(t *testing.T) {
	c := New[string, int](time.Minute, 2)
	c.Put("a", 1)
	c.Erase("a")

	if _, ok := c.Get("a"); ok {
		t.Fatal("erased entry was returned")
	}
}
