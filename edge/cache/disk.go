package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type diskEntry struct {
	key       string
	filePath  string
	size      int64
	createdAt time.Time
	etag      string
	prev      *diskEntry
	next      *diskEntry
}

type DiskCache struct {
	dir                  string
	maxBytes             int64
	used                 int64
	ttl                  time.Duration
	staleDuration        time.Duration
	staleIfErrorDuration time.Duration
	entries              map[string]*diskEntry
	variants             map[string]map[string]struct{}
	head                 *diskEntry
	tail                 *diskEntry
	mu                   sync.Mutex
}

// SetStaleIfError configures how long expired entries remain eligible for stale-if-error fallback.
func (d *DiskCache) SetStaleIfError(dur time.Duration) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.staleIfErrorDuration = dur
	d.mu.Unlock()
}

func NewDiskCache(dir string, maxBytes int64, ttl, staleDuration time.Duration) (*DiskCache, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}

	head := &diskEntry{}
	tail := &diskEntry{}
	head.next = tail
	tail.prev = head

	return &DiskCache{
		dir:           dir,
		maxBytes:      maxBytes,
		ttl:           ttl,
		staleDuration: staleDuration,
		entries:       make(map[string]*diskEntry),
		variants:      make(map[string]map[string]struct{}),
		head:          head,
		tail:          tail,
	}, nil
}

func diskFileName(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:]) + ".bin"
}

func (d *DiskCache) addToFront(e *diskEntry) {
	e.next = d.head.next
	e.prev = d.head
	d.head.next.prev = e
	d.head.next = e
}

func (d *DiskCache) removeEntryNode(e *diskEntry) {
	e.prev.next = e.next
	e.next.prev = e.prev
}

func (d *DiskCache) moveToFront(e *diskEntry) {
	d.removeEntryNode(e)
	d.addToFront(e)
}

func (d *DiskCache) trackVariant(key string) {
	if pipe := strings.IndexByte(key, '|'); pipe != -1 {
		parent := key[:pipe]
		set := d.variants[parent]
		if set == nil {
			set = make(map[string]struct{})
			d.variants[parent] = set
		}
		set[key] = struct{}{}
	}
}

func (d *DiskCache) untrackVariant(key string) {
	if pipe := strings.IndexByte(key, '|'); pipe != -1 {
		parent := key[:pipe]
		if set := d.variants[parent]; set != nil {
			delete(set, key)
			if len(set) == 0 {
				delete(d.variants, parent)
			}
		}
	}
}

func (d *DiskCache) removeEntry(e *diskEntry) {
	d.removeEntryNode(e)
	delete(d.entries, e.key)
	d.untrackVariant(e.key)
	d.used -= e.size
	_ = os.Remove(e.filePath)
}

func (d *DiskCache) evictOldest() {
	lru := d.tail.prev
	if lru == d.head {
		return
	}
	d.removeEntry(lru)
}

func (d *DiskCache) Put(key string, value []byte, etag string, createdAt time.Time) {
	if d == nil || d.maxBytes <= 0 {
		return
	}

	size := int64(len(value))
	if size > d.maxBytes {
		return
	}

	d.mu.Lock()
	maxAge := d.ttl + d.staleDuration + d.staleIfErrorDuration
	d.mu.Unlock()

	if time.Since(createdAt) > maxAge {
		return
	}

	path := filepath.Join(d.dir, diskFileName(key))
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, value, 0o644); err != nil {
		return
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if existing, ok := d.entries[key]; ok {
		d.used -= existing.size
		existing.size = size
		existing.createdAt = createdAt
		existing.etag = etag
		d.used += size
		d.moveToFront(existing)
	} else {
		e := &diskEntry{
			key:       key,
			filePath:  path,
			size:      size,
			createdAt: createdAt,
			etag:      etag,
		}
		d.entries[key] = e
		d.trackVariant(key)
		d.addToFront(e)
		d.used += size
	}

	for d.used > d.maxBytes && d.tail.prev != d.head {
		d.evictOldest()
	}
}

func (d *DiskCache) readEntry(key string, allowExpired bool) ([]byte, string, time.Time, ItemState, bool) {
	if d == nil {
		return nil, "", time.Time{}, StateMiss, false
	}

	d.mu.Lock()
	e, ok := d.entries[key]
	if !ok {
		d.mu.Unlock()
		return nil, "", time.Time{}, StateMiss, false
	}

	age := time.Since(e.createdAt)
	maxRetention := d.ttl + d.staleDuration + d.staleIfErrorDuration
	if age > maxRetention {
		d.removeEntry(e)
		d.mu.Unlock()
		return nil, "", time.Time{}, StateMiss, false
	}

	if !allowExpired && age > d.ttl+d.staleDuration {
		d.mu.Unlock()
		return nil, "", time.Time{}, StateMiss, false
	}

	filePath := e.filePath
	etag := e.etag
	createdAt := e.createdAt
	state := StateFresh
	if age > d.ttl {
		state = StateStale
	}
	d.moveToFront(e)
	d.mu.Unlock()

	data, err := os.ReadFile(filePath)
	if err != nil {
		d.Delete(key)
		return nil, "", time.Time{}, StateMiss, false
	}

	return data, etag, createdAt, state, true
}

func (d *DiskCache) Get(key string) ([]byte, string, time.Time, ItemState) {
	data, etag, createdAt, state, ok := d.readEntry(key, false)
	if !ok {
		return nil, "", time.Time{}, StateMiss
	}
	return data, etag, createdAt, state
}

// GetExpired returns a cached entry even if past TTL+StaleDuration, as long as it
// remains within the stale-if-error retention window.
func (d *DiskCache) GetExpired(key string) ([]byte, string, time.Time, bool) {
	data, etag, createdAt, _, ok := d.readEntry(key, true)
	return data, etag, createdAt, ok
}

func (d *DiskCache) DeleteKey(key string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	if e, ok := d.entries[key]; ok {
		d.removeEntry(e)
	}
}

func (d *DiskCache) Delete(key string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	if e, ok := d.entries[key]; ok {
		d.removeEntry(e)
	}
	if set := d.variants[key]; set != nil {
		for vk := range set {
			if e, ok := d.entries[vk]; ok {
				d.removeEntry(e)
			}
		}
		delete(d.variants, key)
	}
}

func (d *DiskCache) DeleteWithPrefix(prefix string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	for k, e := range d.entries {
		if k == prefix || strings.HasPrefix(k, prefix+"?") || strings.HasPrefix(k, prefix+"|") {
			d.removeEntry(e)
		}
	}
}

func (d *DiskCache) Used() int64 {
	if d == nil {
		return 0
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.used
}

func (d *DiskCache) Len() int {
	if d == nil {
		return 0
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.entries)
}
