package trunks

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
)

// liveCalls is a ChannelCounter the test sets per trunk key.
type liveCalls struct {
	mu sync.Mutex
	n  map[core.TrunkKey]int
}

func (l *liveCalls) set(k core.TrunkKey, n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.n == nil {
		l.n = make(map[core.TrunkKey]int)
	}
	l.n[k] = n
}

func (l *liveCalls) TrunkActive(k core.TrunkKey) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.n[k]
}

func host(a netip.Addr) netip.Prefix { return netip.PrefixFrom(a, 32) }

func TestRetiredSourcesStayWhileCallsLive(t *testing.T) {
	src21 := netip.MustParsePrefix("81.2.69.0/24")
	tests := []struct {
		name string
		// change deletes or replaces the trunk; it returns the allowlist
		// expected while the old generation's calls are live.
		change func(t *testing.T, r *Registry, res *fakeResolver) []netip.Prefix
		// after is the allowlist once those calls ended.
		after []netip.Prefix
	}{
		{
			name: "delete",
			change: func(t *testing.T, r *Registry, _ *fakeResolver) []netip.Prefix {
				if err := r.Delete(agency, "main"); err != nil {
					t.Fatal(err)
				}
				return []netip.Prefix{host(pubA), src21}
			},
		},
		{
			name: "re-put with a new address",
			change: func(t *testing.T, r *Registry, res *fakeResolver) []netip.Prefix {
				res.set("sip.carrier.test", pubB)
				mustPut(t, r, agency, "main", validSpec()) // no inbound_source_cidrs any more
				return []netip.Prefix{host(pubA), host(pubB), src21}
			},
			after: []netip.Prefix{host(pubB)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := newResolver("sip.carrier.test", []netip.Addr{pubA})
			calls := &liveCalls{}
			clock := newFakeClock()
			r, src := newTestRegistry(t, res, func(c *Config) { c.Channels = calls; c.Clock = clock })
			key := core.TrunkKey{Consumer: agency, ID: "main"}
			spec := validSpec()
			spec.InboundSourceCIDRs = []string{src21.String()}
			mustPut(t, r, agency, "main", spec)
			calls.set(key, 1)

			want := tt.change(t, r, res)
			if got := src.last(); !slices.Equal(got, want) {
				t.Fatalf("allowlist with a live call = %v, want %v", got, want)
			}
			// The retired sources admit in-dialog traffic only: no new
			// INVITE from them finds the old generation.
			if tt.after == nil && len(r.BySource(pubA)) != 0 {
				t.Fatalf("BySource(old address) = %v after delete", r.BySource(pubA))
			}
			waitFor(t, "sweep scheduled", func() bool { return clock.pending() > 0 })
			clock.Advance(time.Minute) // a sweep while the call is still live keeps them
			waitFor(t, "next sweep", func() bool { return clock.pending() > 0 })
			if got := src.last(); !slices.Equal(got, want) {
				t.Fatalf("allowlist after a sweep with a live call = %v", got)
			}

			calls.set(key, 0)
			clock.Advance(time.Minute)
			waitFor(t, "retired sources dropped", func() bool { return slices.Equal(src.last(), tt.after) })
			waitFor(t, "sweep loop ended", func() bool {
				r.mu.RLock()
				defer r.mu.RUnlock()
				return !r.sweeping
			})
		})
	}
}

func TestNoLiveCallsDropsSourcesAtOnce(t *testing.T) {
	res := newResolver("sip.carrier.test", []netip.Addr{pubA})
	r, src := newTestRegistry(t, res, func(c *Config) { c.Channels = &liveCalls{} })
	mustPut(t, r, agency, "main", validSpec())
	if err := r.Delete(agency, "main"); err != nil {
		t.Fatal(err)
	}
	if got := src.last(); len(got) != 0 {
		t.Fatalf("allowlist = %v", got)
	}
}

func TestQuota(t *testing.T) {
	res := newResolver("sip.carrier.test", []netip.Addr{pubA})
	r, _ := newTestRegistry(t, res, func(c *Config) {
		c.Quota = func(c core.ConsumerID) Quota {
			if c == agency {
				return Quota{MaxTrunks: 2, MaxSourceCIDRs: 3}
			}
			return Quota{}
		}
	})
	withSources := func(cidrs ...string) Spec {
		s := validSpec()
		s.InboundSourceCIDRs = cidrs
		return s
	}
	limitReached := func(t *testing.T, err error, field string) {
		t.Helper()
		var ve *ValidationError
		if !errors.As(err, &ve) || ve.First().Problem != ProblemLimitReached || ve.First().Field != field {
			t.Fatalf("err = %v, want %s limit_reached", err, field)
		}
	}
	mustPut(t, r, agency, "a", withSources("81.2.69.0/24", "81.2.70.0/24"))
	mustPut(t, r, agency, "b", validSpec())
	_, _, err := r.Put(t.Context(), agency, "c", validSpec())
	limitReached(t, err, "trunk_id")
	mustPut(t, r, agency, "b", validSpec()) // replacing is not creating
	mustPut(t, r, voiceCore, "c", validSpec())
	mustPut(t, r, voiceCore, "d", validSpec()) // other consumers have their own quota

	_, _, err = r.Put(t.Context(), agency, "b", withSources("81.2.71.0/24", "81.2.72.0/24"))
	limitReached(t, err, "inbound_source_cidrs")
	mustPut(t, r, agency, "b", withSources("81.2.71.0/24")) // exactly at the limit
	if err := r.Delete(agency, "b"); err != nil {
		t.Fatal(err)
	}
	mustPut(t, r, agency, "c", validSpec()) // a slot is free again
}

// withSources returns validSpec with inbound sources n*32 .. n*32+31 (each a
// distinct public /16).
func distinctSources(n int) Spec {
	s := validSpec()
	for j := range 32 {
		k := n*32 + j
		s.InboundSourceCIDRs = append(s.InboundSourceCIDRs, fmt.Sprintf("%d.%d.0.0/16", 20+k/256, k%256))
	}
	return s
}

// Re-PUTting a trunk with a live call many times keeps one retired entry per
// trunk and a bounded allowlist (SEC-H1).
func TestRetiredSourcesBounded(t *testing.T) {
	res := newResolver("sip.carrier.test", []netip.Addr{pubA})
	calls := &liveCalls{}
	r, src := newTestRegistry(t, res, func(c *Config) { c.Channels = calls; c.MaxRetiredSources = 100 })
	key := core.TrunkKey{Consumer: agency, ID: "main"}
	mustPut(t, r, agency, "main", distinctSources(0))
	calls.set(key, 1)
	for i := 1; i <= 100; i++ {
		mustPut(t, r, agency, "main", distinctSources(i))
	}
	r.mu.RLock()
	entries := len(r.retired)
	r.mu.RUnlock()
	if entries != 1 {
		t.Fatalf("%d retired entries, want 1", entries)
	}
	if n := r.retiredCount(agency); n != 100 {
		t.Fatalf("%d retired sources, want the cap of 100", n)
	}
	// Current 32 CIDRs + pinned address + 100 retired.
	if n := len(src.last()); n != 133 {
		t.Fatalf("allowlist of %d prefixes, want 133", n)
	}
	// The newest retired generation is the one kept in full.
	allow := src.last()
	for _, c := range distinctSources(99).InboundSourceCIDRs {
		if !slices.Contains(allow, netip.MustParsePrefix(c)) {
			t.Fatalf("newest retired source %s dropped", c)
		}
	}
	if slices.Contains(allow, netip.MustParsePrefix(distinctSources(1).InboundSourceCIDRs[0])) {
		t.Fatal("oldest retired source kept over the cap")
	}
}

// Re-PUTting the same sources retires nothing; sources the new generation
// has again leave the retired set; another consumer's cap is separate.
func TestRetiredSourcesMerged(t *testing.T) {
	res := newResolver("sip.carrier.test", []netip.Addr{pubA})
	calls := &liveCalls{}
	r, _ := newTestRegistry(t, res, func(c *Config) { c.Channels = calls; c.MaxRetiredSources = 40 })
	key := core.TrunkKey{Consumer: agency, ID: "main"}
	mustPut(t, r, agency, "main", distinctSources(0))
	calls.set(key, 1)
	for range 5 {
		mustPut(t, r, agency, "main", distinctSources(0))
	}
	if n := r.retiredCount(agency); n != 0 {
		t.Fatalf("%d retired after identical re-PUTs", n)
	}
	mustPut(t, r, agency, "main", distinctSources(1)) // gen 0 retires
	if n := r.retiredCount(agency); n != 32 {
		t.Fatalf("%d retired, want 32", n)
	}
	mustPut(t, r, agency, "main", distinctSources(0)) // gen 0 is current again, gen 1 retires
	if n := r.retiredCount(agency); n != 32 {
		t.Fatalf("%d retired after swapping back, want 32", n)
	}
	other := core.TrunkKey{Consumer: voiceCore, ID: "x"}
	mustPut(t, r, voiceCore, "x", distinctSources(5))
	calls.set(other, 1)
	mustPut(t, r, voiceCore, "x", distinctSources(6))
	if a, v := r.retiredCount(agency), r.retiredCount(voiceCore); a != 32 || v != 32 {
		t.Fatalf("retired agency=%d voice-core=%d, want 32 each", a, v)
	}
	if err := r.Delete(agency, "main"); err != nil {
		t.Fatal(err)
	}
	// gen 0 retires again: gen 1 and gen 0 merge in one entry, capped at 40.
	if n := r.retiredCount(agency); n != 40 {
		t.Fatalf("%d retired after delete, want 40", n)
	}
}
