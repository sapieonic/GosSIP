package netguard

import (
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

// Verdict is the outcome of SourceFilter.Check.
type Verdict uint8

// Verdicts. Everything but Allowed means: drop silently, send nothing.
const (
	Allowed         Verdict = iota
	DropUnknown             // source is not in the allowlist
	DropRateLimited         // source is allowed but over its token bucket
	DropBanned              // source flooded and is banned for Limits.BanFor
)

// String returns the reason label used in logs and metrics.
func (v Verdict) String() string {
	switch v {
	case Allowed:
		return "allowed"
	case DropUnknown:
		return "unknown_source"
	case DropRateLimited:
		return "rate_limited"
	case DropBanned:
		return "banned"
	}
	return "unknown"
}

// Limits configures the per-source-IP token buckets of a SourceFilter
// (prior-art PA-9). Zero fields take the defaults.
type Limits struct {
	Rate         float64       // packets per second per source IP; default 50
	Burst        int           // bucket size; default 100
	BanThreshold int           // over-limit packets within one second that start a ban; default Burst
	BanFor       time.Duration // ban length; default 60 s
	MaxTracked   int           // per-IP buckets kept; default 65536 (beyond it, one shared bucket)
}

func (l Limits) withDefaults() Limits {
	if l.Rate <= 0 {
		l.Rate = 50
	}
	if l.Burst <= 0 {
		l.Burst = 100
	}
	if l.BanThreshold <= 0 {
		l.BanThreshold = l.Burst
	}
	if l.BanFor <= 0 {
		l.BanFor = time.Minute
	}
	if l.MaxTracked <= 0 {
		l.MaxTracked = 1 << 16
	}
	return l
}

// SourceFilter decides whether a packet or connection from a source IP is
// processed at all. It holds an atomically swapped snapshot of the allowed
// prefixes (fed by the trunk registry) and a token bucket per allowed source
// IP. Unknown sources cost one map lookup and a short prefix scan, take no
// lock and create no state. Check and Allow do not allocate for an IP that
// has been seen before. A SourceFilter is safe for concurrent use.
type SourceFilter struct {
	lim     Limits
	burst   float64
	perNano float64 // tokens per nanosecond

	set atomic.Pointer[allowSet]

	mu       sync.Mutex
	buckets  map[netip.Addr]*bucket
	overflow bucket
}

type allowSet struct {
	hosts    map[netip.Addr]struct{}
	prefixes []netip.Prefix
}

func (s *allowSet) contains(ip netip.Addr) bool {
	if _, ok := s.hosts[ip]; ok {
		return true
	}
	for _, p := range s.prefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

type bucket struct {
	tokens      float64
	last        int64 // unix nanoseconds of the last refill
	overStart   int64 // start of the current one-second over-limit window
	over        int
	bannedUntil int64
}

// NewSourceFilter returns a filter that allows nothing until Update is called.
func NewSourceFilter(l Limits) *SourceFilter {
	l = l.withDefaults()
	f := &SourceFilter{
		lim:     l,
		burst:   float64(l.Burst),
		perNano: l.Rate / float64(time.Second),
		buckets: make(map[netip.Addr]*bucket),
	}
	f.set.Store(&allowSet{})
	f.overflow.tokens = f.burst
	return f
}

// Update replaces the allowlist atomically. Invalid prefixes are ignored;
// IPv4-mapped IPv6 prefixes are stored as IPv4. Buckets of sources that are
// no longer allowed are discarded.
func (f *SourceFilter) Update(prefixes []netip.Prefix) {
	s := &allowSet{hosts: make(map[netip.Addr]struct{})}
	for _, p := range prefixes {
		p = normalizePrefix(p)
		if !p.IsValid() {
			continue
		}
		if p.IsSingleIP() {
			s.hosts[p.Addr()] = struct{}{}
			continue
		}
		s.prefixes = append(s.prefixes, p)
	}
	f.set.Store(s)

	f.mu.Lock()
	for ip := range f.buckets {
		if !s.contains(ip) {
			delete(f.buckets, ip)
		}
	}
	f.mu.Unlock()
}

func normalizePrefix(p netip.Prefix) netip.Prefix {
	if !p.IsValid() {
		return netip.Prefix{}
	}
	a := p.Addr().WithZone("")
	bits := p.Bits()
	if a.Is4In6() {
		if bits < 96 {
			return netip.Prefix{}
		}
		a, bits = a.Unmap(), bits-96
	}
	return netip.PrefixFrom(a, bits).Masked()
}

// Allowed reports whether ip is in the allowlist, without touching its rate
// limit. Use it where a packet is not being counted, for example to decide
// whether to log.
func (f *SourceFilter) Allowed(ip netip.Addr) bool {
	return f.set.Load().contains(ip.WithZone("").Unmap())
}

// Allow is Check(ip, now) == Allowed.
func (f *SourceFilter) Allow(ip netip.Addr, now time.Time) bool {
	return f.Check(ip, now) == Allowed
}

// Check decides on one packet (or one accepted connection) from ip at now.
// An allowed source takes one token from its bucket. Without a token the
// packet is dropped as DropRateLimited; BanThreshold such drops within one
// second ban the source for BanFor (DropBanned).
func (f *SourceFilter) Check(ip netip.Addr, now time.Time) Verdict {
	ip = ip.WithZone("").Unmap()
	if !f.set.Load().contains(ip) { // guard:M2
		return DropUnknown
	}
	ns := now.UnixNano()
	f.mu.Lock()
	b := f.buckets[ip]
	if b == nil {
		b = f.newBucket(ip, ns)
	}
	v := f.take(b, ns)
	f.mu.Unlock()
	return v
}

// newBucket is called with f.mu held.
func (f *SourceFilter) newBucket(ip netip.Addr, ns int64) *bucket {
	if len(f.buckets) >= f.lim.MaxTracked {
		f.sweep(ns)
		if len(f.buckets) >= f.lim.MaxTracked {
			return &f.overflow
		}
	}
	b := &bucket{tokens: f.burst, last: ns}
	f.buckets[ip] = b
	return b
}

// sweep drops buckets that are full again and not banned: they carry no
// state worth keeping. Called with f.mu held.
func (f *SourceFilter) sweep(ns int64) {
	for ip, b := range f.buckets {
		f.refill(b, ns)
		if b.tokens >= f.burst && ns >= b.bannedUntil {
			delete(f.buckets, ip)
		}
	}
}

func (f *SourceFilter) refill(b *bucket, ns int64) {
	if d := ns - b.last; d > 0 {
		b.tokens = min(f.burst, b.tokens+float64(d)*f.perNano)
		b.last = ns
	}
}

func (f *SourceFilter) take(b *bucket, ns int64) Verdict {
	if ns < b.bannedUntil {
		return DropBanned
	}
	f.refill(b, ns)
	if b.tokens >= 1 {
		b.tokens--
		return Allowed
	}
	if ns-b.overStart > int64(time.Second) {
		b.overStart, b.over = ns, 0
	}
	b.over++
	if b.over >= f.lim.BanThreshold {
		b.bannedUntil = ns + int64(f.lim.BanFor)
		b.over, b.tokens = 0, 0
	}
	return DropRateLimited
}
