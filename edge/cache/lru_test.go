package cache

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestCacheHit(t *testing.T) {
	c := NewCache(1024, 5*time.Second)
	c.Set("cat.png", []byte("imagedata"))

	val, etag, ok := c.Get("cat.png")
	if !ok {
		t.Fatal("expected hit, got miss")
	}
	if string(val) != "imagedata" {
		t.Fatal("wrong value returned")
	}
	if etag == "" {
		t.Fatal("expected etag to be set")
	}
}

func TestCacheMiss(t *testing.T) {
	c := NewCache(1024, 5*time.Second)

	_, _, ok := c.Get("ghost.png")
	if ok {
		t.Fatal("expected miss, got hit")
	}
}

func TestEviction(t *testing.T) {
	// capacity = 10 bytes
	c := NewCache(10, 5*time.Second)

	c.Set("a", []byte("12345"))
	c.Set("b", []byte("12345"))
	c.Set("c", []byte("12345"))

	_, _, ok := c.Get("a")
	if ok {
		t.Fatal("a should have been evicted")
	}
}

func TestDelete(t *testing.T) {
	c := NewCache(1024, 5*time.Second)
	c.Set("logo.png", []byte("data"))
	c.Delete("logo.png")

	_, _, ok := c.Get("logo.png")
	if ok {
		t.Fatal("should have been deleted")
	}
}

func TestDeleteWithPrefix(t *testing.T) {
	c := NewCache(1024, 5*time.Second)
	c.Set("cat.png", []byte("latest"))
	c.Set("cat.png?v=1", []byte("version1"))
	c.Set("cat.png?v=2", []byte("version2"))
	c.Set("dog.png", []byte("dog"))

	c.DeleteWithPrefix("cat.png")

	if _, _, ok := c.Get("cat.png"); ok {
		t.Fatal("cat.png should have been deleted")
	}
	if _, _, ok := c.Get("cat.png?v=1"); ok {
		t.Fatal("cat.png?v=1 should have been deleted")
	}
	if _, _, ok := c.Get("cat.png?v=2"); ok {
		t.Fatal("cat.png?v=2 should have been deleted")
	}
	if _, _, ok := c.Get("dog.png"); !ok {
		t.Fatal("dog.png should NOT have been deleted")
	}
}

func TestLRUOrder(t *testing.T) {
	c := NewCache(10, 5*time.Second)
	c.Set("a", []byte("12345"))
	c.Set("b", []byte("12345"))

	c.Get("a")
	c.Set("c", []byte("12345"))

	_, _, aOk := c.Get("a")
	_, _, bOk := c.Get("b")

	if !aOk {
		t.Fatal("a should still be in cache")
	}
	if bOk {
		t.Fatal("b should have been evicted")
	}
}

func TestStaleWhileRevalidate(t *testing.T) {
	// TTL = 50ms, Stale window = 60ms (Total lifetime before dead: 110ms)
	c := NewCache(1024, 50*time.Millisecond, 60*time.Millisecond)
	c.Set("article.html", []byte("v1-content"))

	// 1. Immediately: should be StateFresh
	val, _, state := c.GetWithStale("article.html")
	if state != StateFresh {
		t.Fatalf("expected StateFresh, got %v", state)
	}
	if string(val) != "v1-content" {
		t.Fatalf("unexpected content: %s", string(val))
	}

	// 2. Wait 70ms: TTL (50ms) has expired, but within Stale window (up to 110ms)
	time.Sleep(70 * time.Millisecond)

	val, _, state = c.GetWithStale("article.html")
	if state != StateStale {
		t.Fatalf("expected StateStale, got %v", state)
	}
	if string(val) != "v1-content" {
		t.Fatalf("expected stale v1 content to still be served, got %s", string(val))
	}

	// 3. Wait another 50ms (total ~120ms): past TTL + Stale duration -> StateMiss
	time.Sleep(50 * time.Millisecond)

	_, _, state = c.GetWithStale("article.html")
	if state != StateMiss {
		t.Fatalf("expected StateMiss after stale window expired, got %v", state)
	}
}

func TestUpdateRefreshesTTL(t *testing.T) {
	c := NewCache(1024, 50*time.Millisecond, 50*time.Millisecond)
	c.Set("page", []byte("old"))

	time.Sleep(60 * time.Millisecond) // now stale

	_, _, state := c.GetWithStale("page")
	if state != StateStale {
		t.Fatalf("expected StateStale, got %v", state)
	}

	// Background revalidation updates the key
	c.Set("page", []byte("new"))

	val, _, state := c.GetWithStale("page")
	if state != StateFresh {
		t.Fatalf("expected StateFresh after Set, got %v", state)
	}
	if string(val) != "new" {
		t.Fatalf("expected 'new', got %s", string(val))
	}
}

func TestDeletePurgesImageVariantsButPreservesVersions(t *testing.T) {
	c := NewCache(4096, 5*time.Second)
	c.Set("cat.png", []byte("orig"))
	c.Set("cat.png|w=400", []byte("resized"))
	c.Set("cat.png?v=1", []byte("v1"))
	c.Set("cat.png?v=1|w=400", []byte("v1-resized"))

	c.Delete("cat.png")

	if _, _, ok := c.Get("cat.png"); ok {
		t.Fatal("cat.png should be deleted")
	}
	if _, _, ok := c.Get("cat.png|w=400"); ok {
		t.Fatal("cat.png|w=400 should be deleted on purge")
	}
	if _, _, ok := c.Get("cat.png?v=1"); !ok {
		t.Fatal("cat.png?v=1 should remain cached")
	}
	if _, _, ok := c.Get("cat.png?v=1|w=400"); !ok {
		t.Fatal("cat.png?v=1|w=400 should remain cached")
	}
}

func TestNegativeCacheAndEvictionCallback(t *testing.T) {
	evictions := 0
	c := NewCache(10, 5*time.Second)
	c.SetOnEvict(func() { evictions++ })

	c.Set("a", []byte("12345"))
	c.Set("b", []byte("12345"))
	c.Set("c", []byte("12345"))
	if evictions != 1 {
		t.Fatalf("expected 1 eviction callback, got %d", evictions)
	}

	c.SetNotFound("missing.png", 50*time.Millisecond)
	if !c.IsNotFound("missing.png") {
		t.Fatal("expected missing.png to be negatively cached")
	}
	c.Delete("missing.png")
	if c.IsNotFound("missing.png") {
		t.Fatal("expected Delete to clear negative cache entry")
	}
}

func TestShardedCache_ConcurrentAndVariants(t *testing.T) {
	c := NewShardedCache(16, 1024*1024, 5*time.Second)
	if len(c.shards) != 16 {
		t.Fatalf("expected 16 shards, got %d", len(c.shards))
	}

	// Ensure variants & versions of the same asset land on the same shard and purge cleanly
	c.Set("hero.png", []byte("orig"))
	c.Set("hero.png|w=400", []byte("w400"))
	c.Set("hero.png?v=1", []byte("v1"))
	c.Set("hero.png?v=1|w=400", []byte("v1-w400"))

	c.Delete("hero.png")
	if _, _, ok := c.Get("hero.png"); ok {
		t.Fatal("hero.png should be deleted")
	}
	if _, _, ok := c.Get("hero.png|w=400"); ok {
		t.Fatal("hero.png|w=400 should be deleted")
	}
	if _, _, ok := c.Get("hero.png?v=1"); !ok {
		t.Fatal("hero.png?v=1 should remain cached")
	}

	c.DeleteWithPrefix("hero.png")
	if _, _, ok := c.Get("hero.png?v=1"); ok {
		t.Fatal("hero.png?v=1 should be deleted by DeleteWithPrefix")
	}
	if _, _, ok := c.Get("hero.png?v=1|w=400"); ok {
		t.Fatal("hero.png?v=1|w=400 should be deleted by DeleteWithPrefix")
	}

	// Concurrent stress test across shards
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				k := fmt.Sprintf("asset-%d.png", (id+j)%20)
				c.Set(k, []byte("payload-bytes"))
				c.Set(k+"|w=200", []byte("opt-bytes"))
				c.Get(k)
				c.Used()
				c.Len()
				if j%10 == 0 {
					c.Delete(k)
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestZeroAndOversizedCapacity(t *testing.T) {
	c := NewCache(10, 5*time.Second)
	c.Set("huge.bin", make([]byte, 100))
	if c.Len() != 0 || c.Used() != 0 {
		t.Fatalf("oversized item should not be cached, len=%d used=%d", c.Len(), c.Used())
	}

	zero := NewCache(0, 5*time.Second)
	zero.Set("a.txt", []byte("hi"))
	if zero.Len() != 0 {
		t.Fatalf("zero-capacity cache should remain empty, len=%d", zero.Len())
	}
}

func TestTieredL1L2Cache_SpillPromoteAndInvalidation(t *testing.T) {
	l2Dir := t.TempDir()
	l2, err := NewDiskCache(l2Dir, 1024, 5*time.Second, 5*time.Second)
	if err != nil {
		t.Fatalf("NewDiskCache failed: %v", err)
	}

	// L1 capacity = 10 bytes (single shard), L2 capacity = 1024 bytes
	c := NewCache(10, 5*time.Second, 5*time.Second)
	c.SetL2(l2)

	c.Set("a", []byte("12345"))
	c.Set("b", []byte("67890"))
	// Adding "c" evicts "a" from L1 RAM -> spills to L2 Disk
	c.Set("c", []byte("abcde"))

	if c.L2().Len() != 1 {
		t.Fatalf("expected 1 spilled item in L2, got %d", c.L2().Len())
	}

	// Reading "a" should hit L2 and promote back into L1 (evicting "b" to L2)
	val, _, state, tier := c.GetWithTier("a")
	if state != StateFresh || tier != TierL2 || string(val) != "12345" {
		t.Fatalf("expected fresh L2 hit '12345', got state=%v tier=%q val=%q", state, tier, string(val))
	}

	// Next read of "a" should now hit L1 RAM directly
	_, _, state2, tier2 := c.GetWithTier("a")
	if state2 != StateFresh || tier2 != TierL1 {
		t.Fatalf("expected promoted L1 hit, got state=%v tier=%q", state2, tier2)
	}

	// Delete must purge from both L1 and L2
	c.Set("a|w=100", []byte("123"))
	c.Delete("a")
	if _, _, st, _ := c.GetWithTier("a"); st != StateMiss {
		t.Fatalf("expected StateMiss for 'a' after Delete, got %v", st)
	}
	if _, _, st, _ := c.GetWithTier("a|w=100"); st != StateMiss {
		t.Fatalf("expected StateMiss for 'a|w=100' after Delete, got %v", st)
	}
	c.DeleteWithPrefix("b")
	if _, _, st, _ := c.GetWithTier("b"); st != StateMiss {
		t.Fatalf("expected StateMiss for 'b' after DeleteWithPrefix, got %v", st)
	}
}

func TestStaleIfError_L1AndL2(t *testing.T) {
	l2, err := NewDiskCache(t.TempDir(), 1024, 30*time.Millisecond, 30*time.Millisecond)
	if err != nil {
		t.Fatalf("NewDiskCache failed: %v", err)
	}

	// L1 capacity = 10 bytes so "cold" spills to L2 when "hot" is inserted
	c := NewCache(10, 30*time.Millisecond, 30*time.Millisecond)
	c.SetL2(l2)
	c.SetStaleIfError(150 * time.Millisecond)

	c.Set("cold", []byte("123456"))
	c.Set("hot", []byte("abcdef")) // evicts "cold" into L2

	// Wait past TTL + StaleDuration (60ms), still inside StaleIfError window (210ms)
	time.Sleep(80 * time.Millisecond)

	// Normal lookups must treat expired items as StateMiss so edge tries upstream
	if _, _, st, _ := c.GetWithTier("hot"); st != StateMiss {
		t.Fatalf("expected StateMiss from L1 past SWR window, got %v", st)
	}
	if _, _, st, _ := c.GetWithTier("cold"); st != StateMiss {
		t.Fatalf("expected StateMiss from L2 past SWR window, got %v", st)
	}

	// Fallback lookups must still retrieve expired items from both L1 and L2
	valHot, _, tierHot, okHot := c.GetStaleIfError("hot")
	if !okHot || tierHot != TierL1 || string(valHot) != "abcdef" {
		t.Fatalf("expected L1 stale-if-error hit 'abcdef', got ok=%v tier=%q val=%q", okHot, tierHot, string(valHot))
	}
	valCold, _, tierCold, okCold := c.GetStaleIfError("cold")
	if !okCold || tierCold != TierL2 || string(valCold) != "123456" {
		t.Fatalf("expected L2 stale-if-error hit '123456', got ok=%v tier=%q val=%q", okCold, tierCold, string(valCold))
	}

	// After TTL + Stale + StaleIfError (210ms total), items must expire completely
	time.Sleep(150 * time.Millisecond)
	if _, _, _, ok := c.GetStaleIfError("hot"); ok {
		t.Fatal("expected L1 item to expire after stale-if-error window")
	}
	if _, _, _, ok := c.GetStaleIfError("cold"); ok {
		t.Fatal("expected L2 item to expire after stale-if-error window")
	}
}


