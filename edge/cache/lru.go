package cache

import (
	"strings"
	"sync"
	"time"
)

type Cache struct {
	capacity      int64
	used          int64
	items         map[string]*Node
	notFound      map[string]time.Time
	head          *Node
	tail          *Node
	mu            sync.RWMutex
	ttl           time.Duration
	staleDuration time.Duration
	onEvict       func()
}

type ItemState int

const (
	StateMiss ItemState = iota
	StateFresh
	StateStale
)

func NewCache(capacity int64, ttl time.Duration, staleDuration ...time.Duration) *Cache {

	head := &Node{}
	tail := &Node{}
	head.next = tail
	tail.prev = head

	stale := 1 * time.Minute
	if len(staleDuration) > 0 {
		stale = staleDuration[0]
	}

	return &Cache{
		capacity:      capacity,
		items:         make(map[string]*Node),
		notFound:      make(map[string]time.Time),
		head:          head,
		tail:          tail,
		ttl:           ttl,
		staleDuration: stale,
	}

}

func (c *Cache) SetOnEvict(fn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onEvict = fn
}

func (c *Cache) addToFront(node *Node) {
	node.next = c.head.next
	node.prev = c.head
	c.head.next.prev = node
	c.head.next = node
}

func (c *Cache) removeNode(node *Node) {
	node.prev.next = node.next
	node.next.prev = node.prev

}

func (c *Cache) moveToFront(node *Node) {
	c.removeNode(node)
	c.addToFront(node)

}

func (c *Cache) evict() {
	lru := c.tail.prev
	if lru == c.head {
		return
	}
	c.removeNode(lru)
	delete(c.items, lru.key)
	c.used -= lru.size
	if c.onEvict != nil {
		c.onEvict()
	}
}

func (c *Cache) Set(key string, value []byte) {

	c.mu.Lock()
	defer c.mu.Unlock()

	delete(c.notFound, key)

	size := int64(len(value))
	if c.capacity > 0 && size > c.capacity {
		return
	}

	// key hai ya nahi
	if node, ok := c.items[key]; ok {
		c.used -= node.size
		node.value = value
		node.size = size
		node.createdAt = time.Now()
		node.computeETag()
		c.used += size
		c.moveToFront(node)
		for c.used > c.capacity && c.tail.prev != c.head {
			c.evict()
		}
		return
	}

	node := &Node{key: key, value: value, size: size, createdAt: time.Now()}
	node.computeETag()
	c.items[key] = node
	c.addToFront(node)
	c.used += size

	for c.used > c.capacity && c.tail.prev != c.head {
		c.evict()
	}

}

func (c *Cache) SetNotFound(key string, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.notFound[key] = time.Now().Add(ttl)
}

func (c *Cache) IsNotFound(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	exp, ok := c.notFound[key]
	if !ok {
		return false
	}
	if time.Now().After(exp) {
		delete(c.notFound, key)
		return false
	}
	return true
}

func (c *Cache) Delete(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for k, node := range c.items {
		if k == key || strings.HasPrefix(k, key+"|") {
			c.removeNode(node)
			delete(c.items, k)
			c.used -= node.size
		}
	}
	for k := range c.notFound {
		if k == key || strings.HasPrefix(k, key+"|") {
			delete(c.notFound, k)
		}
	}
}

func (c *Cache) DeleteWithPrefix(prefix string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for k, node := range c.items {
		if k == prefix || strings.HasPrefix(k, prefix+"?") || strings.HasPrefix(k, prefix+"|") {
			c.removeNode(node)
			delete(c.items, k)
			c.used -= node.size
		}
	}
	for k := range c.notFound {
		if k == prefix || strings.HasPrefix(k, prefix+"?") || strings.HasPrefix(k, prefix+"|") {
			delete(c.notFound, k)
		}
	}
}

func (c *Cache) Used() int64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.used
}

func (c *Cache) Len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.items)
}

func (c *Cache) GetWithStale(key string) ([]byte, string, ItemState) {
	c.mu.Lock()
	defer c.mu.Unlock()

	node, ok := c.items[key]

	if !ok {
		return nil, "", StateMiss
	}

	age := time.Since(node.createdAt)

	if age <= c.ttl {

		c.moveToFront(node)
		return node.value, node.etag, StateFresh
	}

	if age <= c.ttl+c.staleDuration {
		c.moveToFront(node)
		return node.value, node.etag, StateStale
	}

	c.removeNode(node)
	delete(c.items, key)
	c.used -= node.size
	return nil, "", StateMiss

}

func (c *Cache) Get(key string) ([]byte, string, bool) {
	val, etag, state := c.GetWithStale(key)

	return val, etag, state == StateFresh
}
