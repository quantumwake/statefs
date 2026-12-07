package cache

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestLRUBasicOps(t *testing.T) {
	c := NewLRU(3, time.Minute)
	defer c.Close()

	c.Put("a", []byte("hello"))
	c.Put("b", []byte("world"))

	if v := c.Get("a"); string(v) != "hello" {
		t.Errorf("expected 'hello', got '%s'", v)
	}
	if v := c.Get("b"); string(v) != "world" {
		t.Errorf("expected 'world', got '%s'", v)
	}
	if v := c.Get("c"); v != nil {
		t.Errorf("expected nil, got '%s'", v)
	}
}

func TestLRUEviction(t *testing.T) {
	c := NewLRU(2, time.Minute)
	defer c.Close()

	c.Put("a", []byte("1"))
	c.Put("b", []byte("2"))
	c.Put("c", []byte("3")) // evicts "a"

	if v := c.Get("a"); v != nil {
		t.Error("expected 'a' to be evicted")
	}
	if v := c.Get("b"); v == nil {
		t.Error("expected 'b' to still exist")
	}
	if v := c.Get("c"); v == nil {
		t.Error("expected 'c' to exist")
	}
}

func TestLRUExpiration(t *testing.T) {
	c := NewLRU(10, 50*time.Millisecond)
	defer c.Close()

	c.Put("a", []byte("data"))
	if v := c.Get("a"); v == nil {
		t.Fatal("expected 'a' to exist immediately")
	}

	time.Sleep(100 * time.Millisecond)
	if v := c.Get("a"); v != nil {
		t.Error("expected 'a' to be expired")
	}
}

func TestLRUUpdate(t *testing.T) {
	c := NewLRU(10, time.Minute)
	defer c.Close()

	c.Put("a", []byte("v1"))
	c.Put("a", []byte("v2"))

	if v := c.Get("a"); string(v) != "v2" {
		t.Errorf("expected 'v2', got '%s'", v)
	}
	if c.Len() != 1 {
		t.Errorf("expected len 1, got %d", c.Len())
	}
}

func TestLRURemove(t *testing.T) {
	c := NewLRU(10, time.Minute)
	defer c.Close()

	c.Put("a", []byte("data"))
	c.Remove("a")

	if v := c.Get("a"); v != nil {
		t.Error("expected 'a' to be removed")
	}
}

func TestLRUConcurrentAccess(t *testing.T) {
	c := NewLRU(100, time.Minute)
	defer c.Close()

	var wg sync.WaitGroup
	writers := 10
	readsPerWriter := 100

	// Concurrent writers, each writing to their own key space.
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < readsPerWriter; i++ {
				key := fmt.Sprintf("w%d-k%d", id, i)
				c.Put(key, []byte(fmt.Sprintf("val-%d-%d", id, i)))
			}
		}(w)
	}

	// Concurrent readers hitting the same keys.
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < readsPerWriter; i++ {
				key := fmt.Sprintf("w%d-k%d", id, i)
				c.Get(key) // may or may not find it — that's fine
			}
		}(w)
	}

	wg.Wait()

	// Sanity check: cache should have entries (capped at maxSize=100).
	if c.Len() == 0 {
		t.Error("expected cache to have entries after concurrent writes")
	}
	if c.Len() > 100 {
		t.Errorf("cache exceeded maxSize: got %d", c.Len())
	}
}
