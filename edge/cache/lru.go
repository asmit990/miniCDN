package cache

import (
	"strings"
	"sync"
	"time"
)

const (
	defaultShards      = 16
	minShardedCapacity = 64 * 1024 // keep small test caches single-shard for exact global LRU order
)

type ItemState int

const (
	StateMiss ItemState = iota
	StateFresh
	StateStale
)

type CacheTier string

const (
	TierNone CacheTier = ""
	TierL1   CacheTier = "L1"
	TierL2   CacheTier = "L2"
)

type evictedItem struct {
	key       string
	value     []byte
	etag      string
	createdAt time.Time
	onEvict   func()
}

// Cache is a sharded, thread-safe, byte-bounded in-memory L1 LRU cache with
// optional L2 disk spill/promotion, stale-while-revalidate, and short-lived negative caching.
type Cache struct {
	shards []*lruShard
	l2     *DiskCache
}

type lruShard struct {
	capacity      int64
	used          int64
	items         map[string]*Node
	variants      map[string]map[string]struct{} // unversioned key -> optimized variant keys (key|...)
	notFound      map[string]time.Time
	head          *Node
	tail          *Node
	mu                   sync.Mutex
	ttl                  time.Duration
	staleDuration        time.Duration
	staleIfErrorDuration time.Duration
	onEvict              func()
}

// NewCache creates a Cache. For production capacities (>= 64 KiB) it automatically
// partitions across 16 independent shards to eliminate single-mutex contention.
func NewCache(capacity int64, ttl time.Duration, staleDuration ...time.Duration) *Cache {
	numShards := 1
	if capacity >= minShardedCapacity {
		numShards = defaultShards
	}
	return NewShardedCache(numShards, capacity, ttl, staleDuration...)
}

// NewShardedCache creates a Cache partitioned across numShards independent LRU shards.
func NewShardedCache(numShards int, capacity int64, ttl time.Duration, staleDuration ...time.Duration) *Cache {
	if numShards < 1 {
		numShards = 1
	}

	stale := 1 * time.Minute
	if len(staleDuration) > 0 {
		stale = staleDuration[0]
	}

	perShardCap := capacity / int64(numShards)
	remainder := capacity % int64(numShards)

	shards := make([]*lruShard, numShards)
	for i := 0; i < numShards; i++ {
		capForShard := perShardCap
		if int64(i) < remainder {
			capForShard++
		}
		shards[i] = newLRUShard(capForShard, ttl, stale)
	}

	return &Cache{shards: shards}
}

func newLRUShard(capacity int64, ttl, stale time.Duration) *lruShard {
	head := &Node{}
	tail := &Node{}
	head.next = tail
	tail.prev = head

	return &lruShard{
		capacity:      capacity,
		items:         make(map[string]*Node),
		variants:      make(map[string]map[string]struct{}),
		notFound:      make(map[string]time.Time),
		head:          head,
		tail:          tail,
		ttl:           ttl,
		staleDuration: stale,
	}
}

// SetL2 attaches an L2 DiskCache tier for cold spill on L1 eviction and automatic promotion on L2 hit.
func (c *Cache) SetL2(d *DiskCache) {
	c.l2 = d
	if d != nil && len(c.shards) > 0 {
		c.shards[0].mu.Lock()
		sie := c.shards[0].staleIfErrorDuration
		c.shards[0].mu.Unlock()
		if sie > 0 {
			d.SetStaleIfError(sie)
		}
	}
}

// SetStaleIfError configures how long expired entries remain eligible for RFC 5861
// stale-if-error fallback when origin is unavailable.
func (c *Cache) SetStaleIfError(d time.Duration) {
	for _, s := range c.shards {
		s.mu.Lock()
		s.staleIfErrorDuration = d
		s.mu.Unlock()
	}
	if c.l2 != nil {
		c.l2.SetStaleIfError(d)
	}
}

// L2 returns the attached L2 DiskCache, or nil if L2 tiering is disabled.
func (c *Cache) L2() *DiskCache {
	return c.l2
}

// baseKey returns the asset key before any query ("?") or variant ("|") suffix,
// ensuring all versions and optimized variants of an asset map to the same shard.
func baseKey(key string) string {
	idx := len(key)
	if q := strings.IndexByte(key, '?'); q != -1 && q < idx {
		idx = q
	}
	if p := strings.IndexByte(key, '|'); p != -1 && p < idx {
		idx = p
	}
	return key[:idx]
}

// fnv32a computes a zero-allocation FNV-1a 32-bit hash for shard selection.
func fnv32a(s string) uint32 {
	const (
		offset32 = 2166136261
		prime32  = 16777619
	)
	var h uint32 = offset32
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= prime32
	}
	return h
}

func (c *Cache) shardFor(key string) *lruShard {
	if len(c.shards) == 1 {
		return c.shards[0]
	}
	h := fnv32a(baseKey(key))
	return c.shards[h%uint32(len(c.shards))]
}

// SetOnEvict registers a callback invoked whenever an entry is evicted due to capacity.
func (c *Cache) SetOnEvict(fn func()) {
	for _, s := range c.shards {
		s.mu.Lock()
		s.onEvict = fn
		s.mu.Unlock()
	}
}

func (s *lruShard) addToFront(node *Node) {
	node.next = s.head.next
	node.prev = s.head
	s.head.next.prev = node
	s.head.next = node
}

func (s *lruShard) removeNode(node *Node) {
	node.prev.next = node.next
	node.next.prev = node.prev
}

func (s *lruShard) moveToFront(node *Node) {
	s.removeNode(node)
	s.addToFront(node)
}

func (s *lruShard) trackVariant(key string) {
	if pipe := strings.IndexByte(key, '|'); pipe != -1 {
		parent := key[:pipe]
		set := s.variants[parent]
		if set == nil {
			set = make(map[string]struct{})
			s.variants[parent] = set
		}
		set[key] = struct{}{}
	}
}

func (s *lruShard) untrackVariant(key string) {
	if pipe := strings.IndexByte(key, '|'); pipe != -1 {
		parent := key[:pipe]
		if set := s.variants[parent]; set != nil {
			delete(set, key)
			if len(set) == 0 {
				delete(s.variants, parent)
			}
		}
	}
}

func (s *lruShard) evictOne() (evictedItem, bool) {
	lru := s.tail.prev
	if lru == s.head {
		return evictedItem{}, false
	}
	s.removeNode(lru)
	delete(s.items, lru.key)
	s.untrackVariant(lru.key)
	s.used -= lru.size
	return evictedItem{
		key:       lru.key,
		value:     lru.value,
		etag:      lru.etag,
		createdAt: lru.createdAt,
		onEvict:   s.onEvict,
	}, true
}

func (c *Cache) Set(key string, value []byte) {
	if c.l2 != nil {
		c.l2.DeleteKey(key)
	}
	c.setInternal(key, value, "", time.Now(), true)
}

func (c *Cache) setInternal(key string, value []byte, precomputedETag string, createdAt time.Time, spillToL2 bool) {
	s := c.shardFor(key)
	var evicted []evictedItem

	s.mu.Lock()
	delete(s.notFound, key)

	size := int64(len(value))
	if s.capacity <= 0 || size > s.capacity {
		s.mu.Unlock()
		if c.l2 != nil && spillToL2 {
			// Oversized for L1 shard — store directly in L2 if it fits there
			n := &Node{value: value}
			if precomputedETag != "" {
				n.etag = precomputedETag
			} else {
				n.computeETag()
			}
			c.l2.Put(key, value, n.etag, createdAt)
		}
		return
	}

	if node, ok := s.items[key]; ok {
		s.used -= node.size
		node.value = value
		node.size = size
		node.createdAt = createdAt
		if precomputedETag != "" {
			node.etag = precomputedETag
		} else {
			node.computeETag()
		}
		s.used += size
		s.moveToFront(node)
	} else {
		node := &Node{key: key, value: value, size: size, createdAt: createdAt}
		if precomputedETag != "" {
			node.etag = precomputedETag
		} else {
			node.computeETag()
		}
		s.items[key] = node
		s.trackVariant(key)
		s.addToFront(node)
		s.used += size
	}

	for s.used > s.capacity && s.tail.prev != s.head {
		if item, ok := s.evictOne(); ok {
			evicted = append(evicted, item)
		}
	}
	s.mu.Unlock()

	for _, item := range evicted {
		if c.l2 != nil && spillToL2 {
			c.l2.Put(item.key, item.value, item.etag, item.createdAt)
		}
		if item.onEvict != nil {
			item.onEvict()
		}
	}
}

// SetNotFound records a short-lived negative cache entry for a missing key.
func (c *Cache) SetNotFound(key string, ttl time.Duration) {
	s := c.shardFor(key)
	s.mu.Lock()
	s.notFound[key] = time.Now().Add(ttl)
	s.mu.Unlock()
}

// IsNotFound reports whether key has an active negative cache entry.
func (c *Cache) IsNotFound(key string) bool {
	s := c.shardFor(key)
	s.mu.Lock()
	defer s.mu.Unlock()

	exp, ok := s.notFound[key]
	if !ok {
		return false
	}
	if time.Now().After(exp) {
		delete(s.notFound, key)
		return false
	}
	return true
}

// Delete removes key and any unversioned optimized variants (key|...) in O(1 + variants)
// while preserving versioned entries (key?v=...).
func (c *Cache) Delete(key string) {
	s := c.shardFor(key)
	s.mu.Lock()

	if node, ok := s.items[key]; ok {
		s.removeNode(node)
		delete(s.items, key)
		s.used -= node.size
	}
	if set := s.variants[key]; set != nil {
		for vk := range set {
			if node, ok := s.items[vk]; ok {
				s.removeNode(node)
				delete(s.items, vk)
				s.used -= node.size
			}
		}
		delete(s.variants, key)
	}
	delete(s.notFound, key)
	s.mu.Unlock()

	if c.l2 != nil {
		c.l2.Delete(key)
	}
}

// DeleteWithPrefix removes all entries matching prefix, prefix?..., or prefix|...
func (c *Cache) DeleteWithPrefix(prefix string) {
	s := c.shardFor(prefix)
	s.mu.Lock()

	for k, node := range s.items {
		if k == prefix || strings.HasPrefix(k, prefix+"?") || strings.HasPrefix(k, prefix+"|") {
			s.removeNode(node)
			delete(s.items, k)
			s.untrackVariant(k)
			s.used -= node.size
		}
	}
	for k := range s.notFound {
		if k == prefix || strings.HasPrefix(k, prefix+"?") || strings.HasPrefix(k, prefix+"|") {
			delete(s.notFound, k)
		}
	}
	s.mu.Unlock()

	if c.l2 != nil {
		c.l2.DeleteWithPrefix(prefix)
	}
}

func (c *Cache) Used() int64 {
	var total int64
	for _, s := range c.shards {
		s.mu.Lock()
		total += s.used
		s.mu.Unlock()
	}
	return total
}

func (c *Cache) Len() int {
	total := 0
	for _, s := range c.shards {
		s.mu.Lock()
		total += len(s.items)
		s.mu.Unlock()
	}
	return total
}

func (c *Cache) getL1(key string) ([]byte, string, ItemState) {
	s := c.shardFor(key)
	s.mu.Lock()
	defer s.mu.Unlock()

	node, ok := s.items[key]
	if !ok {
		return nil, "", StateMiss
	}

	age := time.Since(node.createdAt)
	if age <= s.ttl {
		s.moveToFront(node)
		return node.value, node.etag, StateFresh
	}

	if age <= s.ttl+s.staleDuration {
		s.moveToFront(node)
		return node.value, node.etag, StateStale
	}

	if s.staleIfErrorDuration > 0 && age <= s.ttl+s.staleDuration+s.staleIfErrorDuration {
		// Retain in cache for stale-if-error fallback if origin fails, while treating as miss normally.
		return nil, "", StateMiss
	}

	s.removeNode(node)
	delete(s.items, key)
	s.untrackVariant(key)
	s.used -= node.size
	return nil, "", StateMiss
}

// GetStaleIfError retrieves an expired entry from L1 or L2 when within the
// stale-if-error retention window, used as a fallback when upstream origin fails.
func (c *Cache) GetStaleIfError(key string) ([]byte, string, CacheTier, bool) {
	s := c.shardFor(key)
	s.mu.Lock()
	if node, ok := s.items[key]; ok {
		age := time.Since(node.createdAt)
		if s.staleIfErrorDuration > 0 && age <= s.ttl+s.staleDuration+s.staleIfErrorDuration {
			s.moveToFront(node)
			val, etag := node.value, node.etag
			s.mu.Unlock()
			return val, etag, TierL1, true
		}
		if age > s.ttl+s.staleDuration+s.staleIfErrorDuration {
			s.removeNode(node)
			delete(s.items, key)
			s.untrackVariant(key)
			s.used -= node.size
		}
	}
	s.mu.Unlock()

	if c.l2 != nil {
		if data, etag, _, ok := c.l2.GetExpired(key); ok {
			return data, etag, TierL2, true
		}
	}

	return nil, "", TierNone, false
}

// GetWithTier checks L1 RAM first, then L2 Disk (promoting L2 hits back into L1 RAM).
func (c *Cache) GetWithTier(key string) ([]byte, string, ItemState, CacheTier) {
	if val, etag, state := c.getL1(key); state != StateMiss {
		return val, etag, state, TierL1
	}

	if c.l2 != nil {
		if data, etag, createdAt, state := c.l2.Get(key); state != StateMiss {
			// Promote cold L2 entry back into hot L1 RAM while preserving original createdAt
			c.setInternal(key, data, etag, createdAt, true)
			return data, etag, state, TierL2
		}
	}

	return nil, "", StateMiss, TierNone
}

func (c *Cache) GetWithStale(key string) ([]byte, string, ItemState) {
	val, etag, state, _ := c.GetWithTier(key)
	return val, etag, state
}

func (c *Cache) Get(key string) ([]byte, string, bool) {
	val, etag, state, _ := c.GetWithTier(key)
	return val, etag, state == StateFresh
}
