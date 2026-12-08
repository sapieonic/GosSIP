package signing

import (
	"strconv"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func TestMemoryNonceCacheExpiry(t *testing.T) {
	clk := &fakeClock{t: time.Unix(testTS, 0)}
	c := NewMemoryNonceCache(clk.Now, 0)
	if c.Seen("agency", "n1", MinNonceTTL) {
		t.Fatal("new nonce reported as seen")
	}
	if !c.Seen("agency", "n1", MinNonceTTL) {
		t.Fatal("repeated nonce not seen")
	}
	if c.Seen("voice-core", "n1", MinNonceTTL) {
		t.Fatal("nonce key does not include the consumer")
	}
	clk.Advance(MinNonceTTL - time.Second)
	if !c.Seen("agency", "n1", MinNonceTTL) {
		t.Fatal("forgotten inside the TTL")
	}
	clk.Advance(time.Second)
	if c.Len() != 0 {
		t.Fatalf("Len %d after expiry, want 0", c.Len())
	}
	if c.Seen("agency", "n1", MinNonceTTL) {
		t.Fatal("expired nonce still seen")
	}
}

func TestMemoryNonceCacheMixedTTL(t *testing.T) {
	clk := &fakeClock{t: time.Unix(testTS, 0)}
	c := NewMemoryNonceCache(clk.Now, 0)
	c.Seen("a", "long", time.Hour)
	c.Seen("a", "short", time.Minute)
	clk.Advance(2 * time.Minute)
	// The long entry blocks the queue head; the short one is still found expired.
	if c.Seen("a", "short", time.Minute) {
		t.Fatal("expired short entry still seen")
	}
	if !c.Seen("a", "long", time.Hour) {
		t.Fatal("long entry forgotten")
	}
}

func TestMemoryNonceCacheFailsClosed(t *testing.T) {
	clk := &fakeClock{t: time.Unix(testTS, 0)}
	c := NewMemoryNonceCache(clk.Now, 3)
	for i := range 3 {
		if c.Seen("a", strconv.Itoa(i), time.Minute) {
			t.Fatal("unexpected seen")
		}
	}
	if !c.Seen("a", "new", time.Minute) {
		t.Fatal("full cache accepted a new nonce")
	}
	clk.Advance(time.Minute)
	if c.Seen("a", "new", time.Minute) {
		t.Fatal("cache did not free expired entries")
	}
}

func TestMemoryNonceCacheCompacts(t *testing.T) {
	clk := &fakeClock{t: time.Unix(testTS, 0)}
	c := NewMemoryNonceCache(clk.Now, 0)
	for i := range 1000 {
		c.Seen("a", strconv.Itoa(i), time.Second)
	}
	clk.Advance(time.Second)
	c.Seen("a", "x", time.Second)
	if len(c.queue) != 1 || cap(c.queue) > 64 && len(c.queue) < cap(c.queue)/4 {
		t.Fatalf("queue len %d cap %d not compacted", len(c.queue), cap(c.queue))
	}
}

func TestMemoryNonceCacheConcurrent(t *testing.T) {
	c := NewMemoryNonceCache(nil, 0)
	var wg sync.WaitGroup
	var mu sync.Mutex
	fresh := 0
	for range 8 {
		wg.Go(func() {
			for i := range 200 {
				if !c.Seen("a", strconv.Itoa(i), time.Minute) {
					mu.Lock()
					fresh++
					mu.Unlock()
				}
			}
		})
	}
	wg.Wait()
	if fresh != 200 {
		t.Fatalf("%d nonces recorded as fresh, want exactly 200", fresh)
	}
}
