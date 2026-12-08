package netguard

import (
	"net/netip"
	"sync"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

func prefixes(ss ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(ss))
	for _, s := range ss {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}

func TestSourceFilterMembership(t *testing.T) {
	f := NewSourceFilter(Limits{})
	ip := netip.MustParseAddr("52.66.1.20")
	if f.Allow(ip, t0) {
		t.Fatal("empty filter allowed a source")
	}
	f.Update(append(prefixes("52.66.1.20/32", "203.0.113.0/28", "2600:1f18::/64", "::ffff:198.51.100.7/128", "::ffff:0.0.0.0/8"), netip.Prefix{}))
	tests := []struct {
		ip   string
		want Verdict
	}{
		{"52.66.1.20", Allowed},
		{"::ffff:52.66.1.20", Allowed},
		{"52.66.1.21", DropUnknown},
		{"203.0.113.0", Allowed},
		{"203.0.113.15", Allowed},
		{"203.0.113.16", DropUnknown},
		{"2600:1f18::abcd", Allowed},
		{"2600:1f18:0:1::1", DropUnknown},
		{"198.51.100.7", Allowed},
		{"0.0.0.1", DropUnknown}, // mapped prefix shorter than /96 is ignored
		{"127.0.0.2", DropUnknown},
	}
	for _, tt := range tests {
		ip := netip.MustParseAddr(tt.ip)
		if got := f.Check(ip, t0); got != tt.want {
			t.Errorf("Check(%s) = %v, want %v", tt.ip, got, tt.want)
		}
		if got := f.Allowed(ip); got != (tt.want == Allowed) {
			t.Errorf("Allowed(%s) = %v", tt.ip, got)
		}
	}
	if f.Allow(netip.Addr{}, t0) {
		t.Error("zero address allowed")
	}

	// Update swaps the whole set: the old entries are gone.
	f.Update(prefixes("198.51.100.0/24"))
	if f.Allow(ip, t0) {
		t.Error("removed source still allowed")
	}
	if !f.Allow(netip.MustParseAddr("198.51.100.200"), t0) {
		t.Error("new prefix not allowed")
	}
	f.Update(nil)
	if f.Allow(netip.MustParseAddr("198.51.100.200"), t0) {
		t.Error("empty update still allows")
	}
}

func TestSourceFilterRateLimitAndBan(t *testing.T) {
	f := NewSourceFilter(Limits{Rate: 10, Burst: 5, BanThreshold: 3, BanFor: 30 * time.Second})
	ip := netip.MustParseAddr("52.66.1.20")
	other := netip.MustParseAddr("52.66.1.21")
	f.Update(prefixes("52.66.1.20/31"))

	now := t0
	for i := range 5 {
		if v := f.Check(ip, now); v != Allowed {
			t.Fatalf("packet %d in burst: %v", i, v)
		}
	}
	if v := f.Check(ip, now); v != DropRateLimited {
		t.Fatalf("over burst: %v", v)
	}
	// 100 ms later one token is back (10/s).
	now = now.Add(100 * time.Millisecond)
	if v := f.Check(ip, now); v != Allowed {
		t.Fatalf("after refill: %v", v)
	}
	// The other address of the /31 has its own bucket.
	if v := f.Check(other, now); v != Allowed {
		t.Fatalf("other source: %v", v)
	}
	// Two more over-limit drops in the same second reach the threshold of 3.
	if v := f.Check(ip, now); v != DropRateLimited {
		t.Fatalf("2nd over: %v", v)
	}
	if v := f.Check(ip, now); v != DropRateLimited {
		t.Fatalf("3rd over (ban starts): %v", v)
	}
	now = now.Add(5 * time.Second) // bucket would be full again, but the ban holds
	if v := f.Check(ip, now); v != DropBanned {
		t.Fatalf("during ban: %v", v)
	}
	if v := f.Check(other, now); v != Allowed {
		t.Fatalf("ban leaked to other source: %v", v)
	}
	now = t0.Add(100*time.Millisecond + 30*time.Second)
	if v := f.Check(ip, now); v != Allowed {
		t.Fatalf("after ban: %v", v)
	}
}

func TestSourceFilterSlowOverLimitDoesNotBan(t *testing.T) {
	f := NewSourceFilter(Limits{Rate: 1, Burst: 1, BanThreshold: 3, BanFor: time.Minute})
	ip := netip.MustParseAddr("52.66.1.20")
	f.Update(prefixes("52.66.1.20/32"))
	now := t0
	f.Check(ip, now)
	// Two drops per window, windows more than a second apart: never banned.
	for i := range 10 {
		now = now.Add(1100 * time.Millisecond)
		f.Check(ip, now) // takes the refilled token
		for range 2 {
			if v := f.Check(ip, now); v != DropRateLimited {
				t.Fatalf("round %d: %v", i, v)
			}
		}
	}
}

func TestSourceFilterMaxTracked(t *testing.T) {
	f := NewSourceFilter(Limits{Rate: 1, Burst: 2, MaxTracked: 2})
	f.Update(prefixes("52.66.0.0/16"))
	a := netip.MustParseAddr("52.66.0.1")
	b := netip.MustParseAddr("52.66.0.2")
	c := netip.MustParseAddr("52.66.0.3")
	// Drain a and b so the sweep cannot reclaim them.
	for range 2 {
		f.Check(a, t0)
		f.Check(b, t0)
	}
	// c goes to the shared overflow bucket (2 tokens).
	for i := range 2 {
		if !f.Allow(c, t0) {
			t.Fatalf("overflow bucket refused packet %d within its burst", i)
		}
	}
	if f.Allow(c, t0) {
		t.Fatal("overflow bucket not limited")
	}
	if n := len(f.buckets); n != 2 {
		t.Fatalf("tracked %d buckets, want 2", n)
	}
	// Later, a and b are full again and are swept to make room for c.
	later := t0.Add(10 * time.Second)
	if !f.Allow(c, later) {
		t.Fatal("c refused after sweep")
	}
	if _, ok := f.buckets[c]; !ok {
		t.Fatal("c not tracked after sweep")
	}
}

func TestSourceFilterUpdateDropsStaleBuckets(t *testing.T) {
	f := NewSourceFilter(Limits{})
	f.Update(prefixes("52.66.1.20/32", "52.66.1.21/32"))
	f.Check(netip.MustParseAddr("52.66.1.20"), t0)
	f.Check(netip.MustParseAddr("52.66.1.21"), t0)
	f.Update(prefixes("52.66.1.21/32"))
	if _, ok := f.buckets[netip.MustParseAddr("52.66.1.20")]; ok {
		t.Fatal("bucket of removed source kept")
	}
	if _, ok := f.buckets[netip.MustParseAddr("52.66.1.21")]; !ok {
		t.Fatal("bucket of kept source dropped")
	}
}

func TestSourceFilterAllowDoesNotAllocate(t *testing.T) {
	f := NewSourceFilter(Limits{Rate: 1e9, Burst: 1 << 30})
	f.Update(prefixes("52.66.1.20/32", "203.0.113.0/24", "2600:1f18::/64"))
	host := netip.MustParseAddr("52.66.1.20")
	inPrefix := netip.MustParseAddr("203.0.113.9")
	mapped := netip.MustParseAddr("::ffff:52.66.1.20")
	v6 := netip.MustParseAddr("2600:1f18::1")
	unknown := netip.MustParseAddr("8.8.8.8")
	now := t0
	// Warm up: the first packet of a source creates its bucket.
	for _, ip := range []netip.Addr{host, inPrefix, v6} {
		f.Allow(ip, now)
	}
	for name, ip := range map[string]netip.Addr{"host": host, "prefix": inPrefix, "mapped": mapped, "v6": v6, "unknown": unknown} {
		allocs := testing.AllocsPerRun(1000, func() {
			now = now.Add(time.Microsecond)
			f.Allow(ip, now)
			f.Check(ip, now)
		})
		if allocs != 0 {
			t.Errorf("%s: %v allocations per Allow", name, allocs)
		}
	}
}

func TestSourceFilterConcurrent(t *testing.T) {
	f := NewSourceFilter(Limits{})
	f.Update(prefixes("52.66.1.0/24"))
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			ip := netip.AddrFrom4([4]byte{52, 66, 1, byte(g)})
			for i := range 1000 {
				f.Check(ip, t0.Add(time.Duration(i)*time.Millisecond))
				if i%100 == 0 && g == 0 {
					f.Update(prefixes("52.66.1.0/24"))
				}
			}
		})
	}
	wg.Wait()
}

func TestVerdictString(t *testing.T) {
	for v, want := range map[Verdict]string{Allowed: "allowed", DropUnknown: "unknown_source", DropRateLimited: "rate_limited", DropBanned: "banned", Verdict(99): "unknown"} {
		if got := v.String(); got != want {
			t.Errorf("%d: %q, want %q", v, got, want)
		}
	}
}

func BenchmarkSourceFilterAllow(b *testing.B) {
	f := NewSourceFilter(Limits{Rate: 1e9, Burst: 1 << 30})
	f.Update(prefixes("52.66.1.20/32", "203.0.113.0/24"))
	ip := netip.MustParseAddr("203.0.113.9")
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		f.Allow(ip, t0.Add(time.Duration(i)))
	}
}
