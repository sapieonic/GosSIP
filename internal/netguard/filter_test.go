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
	if f.Allow(ip, TrafficNew, t0) {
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
		if got := f.Check(ip, TrafficNew, t0); got != tt.want {
			t.Errorf("Check(%s) = %v, want %v", tt.ip, got, tt.want)
		}
		if got := f.Allowed(ip); got != (tt.want == Allowed) {
			t.Errorf("Allowed(%s) = %v", tt.ip, got)
		}
	}
	if f.Allow(netip.Addr{}, TrafficNew, t0) {
		t.Error("zero address allowed")
	}

	// Update swaps the whole set: the old entries are gone.
	f.Update(prefixes("198.51.100.0/24"))
	if f.Allow(ip, TrafficNew, t0) {
		t.Error("removed source still allowed")
	}
	if !f.Allow(netip.MustParseAddr("198.51.100.200"), TrafficNew, t0) {
		t.Error("new prefix not allowed")
	}
	f.Update(nil)
	if f.Allow(netip.MustParseAddr("198.51.100.200"), TrafficNew, t0) {
		t.Error("empty update still allows")
	}
}

func TestSourceFilterUnknownSourceDropsEveryKind(t *testing.T) {
	f := NewSourceFilter(Limits{})
	f.Update(prefixes("52.66.1.20/32"))
	stranger := netip.MustParseAddr("52.66.1.21")
	for _, k := range []Traffic{TrafficNew, TrafficDialog, TrafficResponse, TrafficConn, TrafficKnown, TrafficStray, Traffic(99)} {
		if v := f.Check(stranger, k, t0); v != DropUnknown {
			t.Errorf("%v from unknown source: %v", k, v)
		}
	}
	if len(f.buckets) != 0 {
		t.Errorf("unknown source created state: %d buckets", len(f.buckets))
	}
}

func TestSourceFilterRateLimit(t *testing.T) {
	f := NewSourceFilter(Limits{Rate: 10, Burst: 5, DialogRate: 20, DialogBurst: 3})
	ip := netip.MustParseAddr("52.66.1.20")
	other := netip.MustParseAddr("52.66.1.21")
	f.Update(prefixes("52.66.1.20/31"))

	now := t0
	for i := range 5 {
		if v := f.Check(ip, TrafficNew, now); v != Allowed {
			t.Fatalf("packet %d in burst: %v", i, v)
		}
	}
	if v := f.Check(ip, TrafficNew, now); v != DropRateLimited {
		t.Fatalf("over burst: %v", v)
	}
	// TCP connections share the new-request bucket.
	if v := f.Check(ip, TrafficConn, now); v != DropRateLimited {
		t.Fatalf("connection over burst: %v", v)
	}
	// The in-dialog bucket is separate, with its own size.
	for i := range 3 {
		if v := f.Check(ip, TrafficDialog, now); v != Allowed {
			t.Fatalf("dialog packet %d: %v", i, v)
		}
	}
	if v := f.Check(ip, TrafficDialog, now); v != DropRateLimited {
		t.Fatalf("dialog over burst: %v", v)
	}
	// Responses are never limited.
	for i := range 1000 {
		if v := f.Check(ip, TrafficResponse, now); v != Allowed {
			t.Fatalf("response %d: %v", i, v)
		}
	}
	// 100 ms later one new-request token is back (10/s), two dialog ones (20/s).
	now = now.Add(100 * time.Millisecond)
	if v := f.Check(ip, TrafficNew, now); v != Allowed {
		t.Fatalf("after refill: %v", v)
	}
	if v := f.Check(ip, TrafficNew, now); v != DropRateLimited {
		t.Fatalf("second after refill: %v", v)
	}
	for range 2 {
		if v := f.Check(ip, TrafficDialog, now); v != Allowed {
			t.Fatalf("dialog after refill: %v", v)
		}
	}
	// The other address of the /31 has its own buckets.
	if v := f.Check(other, TrafficNew, now); v != Allowed {
		t.Fatalf("other source: %v", v)
	}
}

func TestSourceFilterNeverBans(t *testing.T) {
	f := NewSourceFilter(Limits{Rate: 1, Burst: 1, DialogRate: 1, DialogBurst: 1})
	ip := netip.MustParseAddr("52.66.1.20")
	f.Update(prefixes("52.66.1.20/32"))
	// A long flood far over the limit.
	for i := range 100_000 {
		f.Check(ip, Traffic(i%4), t0.Add(time.Duration(i)*time.Microsecond))
	}
	// As soon as a token is back, the source is served again.
	now := t0.Add(100*time.Millisecond + time.Second)
	for _, k := range []Traffic{TrafficNew, TrafficDialog, TrafficResponse} {
		if v := f.Check(ip, k, now); v != Allowed {
			t.Errorf("%v right after the flood: %v", k, v)
		}
	}
}

// Review finding (a): an off-path attacker spoofs a trunk's address at
// 200 pps for 10 s. The real trunk's responses and in-dialog requests keep
// flowing throughout, and its new requests are served again the moment the
// spoofing stops.
func TestSpoofedFloodDoesNotCutOffTrunk(t *testing.T) {
	f := NewSourceFilter(Limits{})
	trunk := netip.MustParseAddr("203.0.113.5")
	f.Update(prefixes("203.0.113.5/32"))
	const spoofPPS, secs = 200, 10
	step := time.Second / spoofPPS
	for i := range spoofPPS * secs {
		now := t0.Add(time.Duration(i) * step)
		f.Check(trunk, TrafficNew, now) // forged OPTIONS/INVITE
		if i%10 == 0 {                  // the real trunk, 20 pps of call traffic
			if v := f.Check(trunk, TrafficResponse, now); v != Allowed {
				t.Fatalf("t=%v: trunk response dropped: %v", now.Sub(t0), v)
			}
			if v := f.Check(trunk, TrafficDialog, now); v != Allowed {
				t.Fatalf("t=%v: trunk BYE dropped: %v", now.Sub(t0), v)
			}
		}
	}
	after := t0.Add(secs*time.Second + 50*time.Millisecond)
	if v := f.Check(trunk, TrafficNew, after); v != Allowed {
		t.Fatalf("new request after the flood: %v", v)
	}
}

// Review finding (b): a dialler at 30 calls/s through one carrier IP sees
// about 5 packets per call from the carrier (100, 180/183, 200, BYE, the
// odd OPTIONS) plus the 200 to our BYE: none of it is dropped with the
// default limits, at 30 or 100 calls/s, for a minute.
func TestBusyCarrierNeverDropped(t *testing.T) {
	for _, cps := range []int{30, 100} {
		f := NewSourceFilter(Limits{})
		carrier := netip.MustParseAddr("203.0.113.5")
		f.Update(prefixes("203.0.113.5/32"))
		per := []Traffic{TrafficResponse, TrafficResponse, TrafficResponse, TrafficDialog, TrafficResponse}
		step := time.Second / time.Duration(cps*len(per))
		now := t0
		for i := range 60 * cps * len(per) {
			now = now.Add(step)
			k := per[i%len(per)]
			if i%(cps*len(per)) == 0 {
				k = TrafficNew // one OPTIONS ping per second
			}
			if v := f.Check(carrier, k, now); v != Allowed {
				t.Fatalf("%d cps: packet %d (%v) dropped: %v", cps, i, k, v)
			}
		}
	}
}

// A real flood of new INVITEs from an allowed source is still held to the
// configured rate.
func TestNewRequestFloodIsLimited(t *testing.T) {
	f := NewSourceFilter(Limits{})
	ip := netip.MustParseAddr("203.0.113.5")
	f.Update(prefixes("203.0.113.5/32"))
	const pps, secs = 5000, 10
	allowed := 0
	for i := range pps * secs {
		if f.Allow(ip, TrafficNew, t0.Add(time.Duration(i)*time.Second/pps)) {
			allowed++
		}
	}
	// burst + rate × duration, with a little slack for float rounding.
	if want := 200 + 100*secs; allowed < want-2 || allowed > want+2 {
		t.Fatalf("allowed %d of %d, want about %d", allowed, pps*secs, want)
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
		f.Check(a, TrafficNew, t0)
		f.Check(b, TrafficNew, t0)
	}
	// c goes to the shared overflow bucket (2 tokens).
	for i := range 2 {
		if !f.Allow(c, TrafficNew, t0) {
			t.Fatalf("overflow bucket refused packet %d within its burst", i)
		}
	}
	if f.Allow(c, TrafficNew, t0) {
		t.Fatal("overflow bucket not limited")
	}
	if n := len(f.buckets); n != 2 {
		t.Fatalf("tracked %d buckets, want 2", n)
	}
	// Later, a and b are full again and are swept to make room for c.
	later := t0.Add(10 * time.Second)
	if !f.Allow(c, TrafficNew, later) {
		t.Fatal("c refused after sweep")
	}
	if _, ok := f.buckets[c]; !ok {
		t.Fatal("c not tracked after sweep")
	}
}

func TestSourceFilterUpdateDropsStaleBuckets(t *testing.T) {
	f := NewSourceFilter(Limits{})
	f.Update(prefixes("52.66.1.20/32", "52.66.1.21/32"))
	f.Check(netip.MustParseAddr("52.66.1.20"), TrafficNew, t0)
	f.Check(netip.MustParseAddr("52.66.1.21"), TrafficNew, t0)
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
		f.Allow(ip, TrafficNew, now)
	}
	for name, ip := range map[string]netip.Addr{"host": host, "prefix": inPrefix, "mapped": mapped, "v6": v6, "unknown": unknown} {
		allocs := testing.AllocsPerRun(1000, func() {
			now = now.Add(time.Microsecond)
			f.Allow(ip, TrafficNew, now)
			f.Check(ip, TrafficDialog, now)
			f.Check(ip, TrafficResponse, now)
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
				f.Check(ip, TrafficNew, t0.Add(time.Duration(i)*time.Millisecond))
				if i%100 == 0 && g == 0 {
					f.Update(prefixes("52.66.1.0/24"))
				}
			}
		})
	}
	wg.Wait()
}

// A stray response from an allowed source is dropped without touching any bucket (audit
// DOS-2): it can match no client transaction of the edge.
func TestSourceFilterDropsStrayResponses(t *testing.T) {
	f := NewSourceFilter(Limits{Rate: 1, Burst: 1})
	f.Update(prefixes("52.66.1.20/32"))
	trunk := netip.MustParseAddr("52.66.1.20")
	for range 100 {
		if v := f.Check(trunk, TrafficStray, t0); v != DropStray {
			t.Fatalf("stray response: %v, want stray_response", v)
		}
	}
	if v := f.Check(trunk, TrafficNew, t0); v != Allowed {
		t.Fatalf("new request after stray responses: %v, want allowed", v)
	}
	if v := f.Check(trunk, TrafficResponse, t0); v != Allowed {
		t.Fatalf("response: %v, want allowed", v)
	}
}

func TestVerdictString(t *testing.T) {
	for v, want := range map[Verdict]string{Allowed: "allowed", DropUnknown: "unknown_source", DropRateLimited: "rate_limited", DropStray: "stray_response", Verdict(99): "unknown"} {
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
		f.Allow(ip, TrafficNew, t0.Add(time.Duration(i)))
	}
}

// Check is given wall-clock times (Unix nanoseconds inside). A step back of the wall clock
// (NTP) used to freeze the refill until the clock caught up again, so a trunk whose bucket
// happened to be empty had every new INVITE dropped for the length of the step.
func TestSourceFilterSurvivesClockStepBack(t *testing.T) {
	f := NewSourceFilter(Limits{Rate: 10, Burst: 2})
	ip := netip.MustParseAddr("52.66.1.20")
	f.Update(prefixes("52.66.1.20/32"))
	for range 2 {
		if v := f.Check(ip, TrafficNew, t0); v != Allowed {
			t.Fatalf("burst: %v", v)
		}
	}
	back := t0.Add(-time.Hour)
	if v := f.Check(ip, TrafficNew, back); v != DropRateLimited {
		t.Fatalf("empty bucket after the step: %v", v)
	}
	if v := f.Check(ip, TrafficNew, back.Add(time.Second)); v != Allowed {
		t.Fatalf("one second after a step back the bucket must have refilled: %v", v)
	}
}
