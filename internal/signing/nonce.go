package signing

import (
	"sync"
	"time"
)

// DefaultMaxNonces bounds a MemoryNonceCache when no limit is given.
const DefaultMaxNonces = 1 << 20

type nonceKey struct{ consumer, nonce string }

type nonceEntry struct {
	key     nonceKey
	expires time.Time
}

// MemoryNonceCache is an in-memory NonceCache. Entries expire after their TTL and are
// removed in insertion order, so memory stays bounded by the request rate times the TTL.
// When the cache is full of live entries it fails closed: Seen reports true (the request is
// rejected as a replay) rather than forgetting a nonce that is still inside the window.
type MemoryNonceCache struct {
	now func() time.Time
	max int

	mu    sync.Mutex
	seen  map[nonceKey]time.Time
	queue []nonceEntry // insertion order; head at index 0
}

// NewMemoryNonceCache returns an empty cache. now may be nil (time.Now); maxEntries <= 0
// means DefaultMaxNonces.
func NewMemoryNonceCache(now func() time.Time, maxEntries int) *MemoryNonceCache {
	if now == nil {
		now = time.Now
	}
	if maxEntries <= 0 {
		maxEntries = DefaultMaxNonces
	}
	return &MemoryNonceCache{now: now, max: maxEntries, seen: map[nonceKey]time.Time{}}
}

// Seen implements NonceCache.
func (c *MemoryNonceCache) Seen(consumer, nonce string, ttl time.Duration) bool {
	now := c.now()
	k := nonceKey{consumer, nonce}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.expire(now)
	if exp, ok := c.seen[k]; ok && now.Before(exp) {
		return true
	}
	if len(c.seen) >= c.max {
		return true
	}
	exp := now.Add(ttl)
	c.seen[k] = exp
	c.queue = append(c.queue, nonceEntry{key: k, expires: exp})
	return false
}

// Len returns the number of live entries.
func (c *MemoryNonceCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.expire(c.now())
	return len(c.seen)
}

// expire drops expired entries from the head of the queue. TTLs may differ between calls, so
// an entry is only deleted from the map if the queued expiry is still the current one.
func (c *MemoryNonceCache) expire(now time.Time) {
	i := 0
	for ; i < len(c.queue); i++ {
		e := c.queue[i]
		if now.Before(e.expires) {
			break
		}
		if exp, ok := c.seen[e.key]; ok && !now.Before(exp) {
			delete(c.seen, e.key)
		}
	}
	if i > 0 {
		c.queue = c.queue[i:]
		// Reclaim the backing array once most of it is dead.
		if cap(c.queue) > 64 && len(c.queue) < cap(c.queue)/4 {
			c.queue = append([]nonceEntry(nil), c.queue...)
		}
	}
}
