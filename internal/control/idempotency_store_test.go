package control

import (
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/core"
)

// One consumer's volume must never evict another consumer's stored outcomes (review M4).
func TestIdemStoreBoundIsPerConsumer(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s := newIdemStore(func() time.Time { return now }, time.Hour, 3)
	h := bodyHash([]byte(`{}`))
	store := func(c, key string) {
		if r, _ := s.begin(core.ConsumerID(c), key, h); r != idemStarted {
			t.Fatalf("%s/%s: begin = %v", c, key, r)
		}
		s.finish(core.ConsumerID(c), key, &response{})
	}
	store("voice-core", "b1")
	for i := range 50 {
		store("agency", string(rune('a'+i%26))+string(rune('0'+i/26)))
	}
	if r, _ := s.begin(core.ConsumerID("voice-core"), "b1", h); r != idemReplay {
		t.Fatalf("voice-core key evicted by agency traffic: begin = %v", r)
	}
	if got := s.perConsumer[core.ConsumerID("agency")].Len(); got != 3 {
		t.Fatalf("agency keeps %d keys, want 3", got)
	}
	if got := s.len(); got != 4 {
		t.Fatalf("store holds %d keys, want 4", got)
	}
	now = now.Add(2 * time.Hour)
	s.begin(core.ConsumerID("x"), "k", h)
	if got := s.len(); got != 1 {
		t.Fatalf("after expiry the store holds %d keys, want 1", got)
	}
}

// TestIdempotencyKeysPerConsumerFromConfig: GOSSIP_IDEMPOTENCY_KEYS_PER_CONSUMER reaches the
// store.
func TestIdempotencyKeysPerConsumerFromConfig(t *testing.T) {
	opts := OptionsFromConfig(config.Config{IdempotencyKeysPerConsumer: 7})
	opts.BootID, opts.Calls, opts.Trunks = testBootID, newFakeCalls(t, newFakeTrunks(t)), newFakeTrunks(t)
	opts.DIDs, opts.Drainer = newFakeDIDs(newFakeTrunks(t)), &fakeDrainer{now: time.Now}
	s, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	if s.idem.max != 7 {
		t.Errorf("store bound %d, want 7", s.idem.max)
	}
}
