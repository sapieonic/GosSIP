package netguard

import (
	"net/netip"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Verdict is the outcome of SourceFilter.Check.
type Verdict uint8

// Verdicts. Everything but Allowed means: drop silently, send nothing.
//
// There is deliberately no ban. A UDP source address is spoofable, so a
// timed ban lets anyone who can send ~200 forged packets cut a trunk off
// for the whole ban and drop its live calls; a busy carrier could also ban
// itself. A ban adds no flood protection the bucket does not already give:
// an over-limit packet costs one map lookup either way. Over TCP, where the
// source is not spoofable, a drop closes the connection and every reconnect
// is counted as a new request, which throttles a misbehaving peer just as
// well.
const (
	Allowed         Verdict = iota
	DropUnknown             // source is not in the allowlist
	DropRateLimited         // source is allowed but over its token bucket
	DropStray               // source is allowed, the message is a response no transaction of ours can match (TrafficStray)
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
	case DropStray:
		return "stray_response"
	}
	return "unknown"
}

// Limits configures the per-source-IP token buckets of a SourceFilter
// (prior-art PA-9). Zero fields take the defaults.
//
// Each allowed source IP has two buckets. New out-of-dialog requests
// (INVITE without a To tag, OPTIONS, REGISTER, anything unrecognised) and
// new TCP connections take from the tight one (Rate, Burst). In-dialog and
// transaction-continuing requests (ACK, CANCEL, and BYE, PRACK, UPDATE,
// INFO, re-INVITE with a To tag) take from the large one (DialogRate,
// DialogBurst). Responses are never counted: they can only complete our
// own client transactions, and dropping them is what tears down live
// calls. See ClassifySIP.
//
// With a dialog lookup (ClassifySIPKnown, ADRs 0007 and 0042), in-dialog
// requests of a dialog the edge holds, named by its Call-ID and the To tag
// the edge issued, take from a third bucket of their own (KnownRate,
// KnownBurst: TrafficKnown; a new INVITE or other out-of-dialog request is
// counted in the tight one whatever its Call-ID), and in-dialog-looking
// requests of an unknown dialog take from the tight bucket. A spoofed source
// that does not know the edge's tags can put nothing in the known bucket, so
// it cannot starve a trunk's real in-dialog requests; the large bucket is
// then left to keep-alives, partial TCP reads and CANCELs.
//
// The defaults suit a dialler or AI-call platform where one carrier IP (a
// shared SBC) carries many consumers' calls: 100 new requests/s with a
// burst of 200 is far above a carrier's inbound call rate, while in-dialog
// traffic, about 2–5 requests per call, gets ten times that.
type Limits struct {
	Rate        float64 // new requests and TCP connections per second per source IP; default 100
	Burst       int     // bucket size for new requests; default 200
	DialogRate  float64 // in-dialog requests per second per source IP; default 1000
	DialogBurst int     // bucket size for in-dialog requests; default 2000
	KnownRate   float64 // requests of a known dialog (TrafficKnown) per second per source IP; default 2000
	KnownBurst  int     // bucket size for requests of a known dialog; default 4000
	MaxTracked  int     // per-IP buckets kept; default 65536 (beyond it, one shared pair)
}

func (l Limits) withDefaults() Limits {
	if l.Rate <= 0 {
		l.Rate = 100
	}
	if l.Burst <= 0 {
		l.Burst = 200
	}
	if l.DialogRate <= 0 {
		l.DialogRate = 1000
	}
	if l.DialogBurst <= 0 {
		l.DialogBurst = 2000
	}
	if l.KnownRate <= 0 {
		l.KnownRate = 2000
	}
	if l.KnownBurst <= 0 {
		l.KnownBurst = 4000
	}
	if l.MaxTracked <= 0 {
		l.MaxTracked = 1 << 16
	}
	return l
}

// SourceFilter decides whether a packet or connection from a source IP is
// processed at all. It holds an atomically swapped snapshot of the allowed
// prefixes (fed by the trunk registry) and token buckets per allowed source
// IP. Unknown sources cost one map lookup and a binary search over the
// merged prefix ranges, take no lock and create no state. Check and Allow do not allocate for an IP that
// has been seen before. A SourceFilter is safe for concurrent use.
type SourceFilter struct {
	lim       Limits
	newReq    rate
	dialogReq rate
	knownReq  rate

	set atomic.Pointer[allowSet]

	mu       sync.Mutex
	buckets  map[netip.Addr]*source
	overflow source
}

// rate is the refill speed and size of one kind of bucket.
type rate struct {
	burst   float64
	perNano float64 // tokens per nanosecond
}

// allowSet is an immutable allowlist: single addresses in a map and wider
// prefixes as sorted, merged address ranges, so a lookup costs one map probe
// and a binary search however many prefixes the trunks contribute.
type allowSet struct {
	hosts  map[netip.Addr]struct{}
	ranges []addrRange // sorted by lo, disjoint
}

// addrRange is an inclusive range of addresses of one family.
type addrRange struct{ lo, hi netip.Addr }

func (s *allowSet) contains(ip netip.Addr) bool {
	if _, ok := s.hosts[ip]; ok {
		return true
	}
	// The first range starting after ip; the one before it is the only
	// candidate.
	i := sort.Search(len(s.ranges), func(i int) bool { return s.ranges[i].lo.Compare(ip) > 0 })
	return i > 0 && ip.Compare(s.ranges[i-1].hi) <= 0
}

// mergeRanges sorts rs and merges overlapping ranges. Ranges of different
// families never overlap: every IPv4 address sorts before every IPv6 one.
func mergeRanges(rs []addrRange) []addrRange {
	slices.SortFunc(rs, func(a, b addrRange) int { return a.lo.Compare(b.lo) })
	out := rs[:0]
	for _, r := range rs {
		if n := len(out); n > 0 && out[n-1].lo.BitLen() == r.lo.BitLen() && r.lo.Compare(out[n-1].hi) <= 0 {
			if r.hi.Compare(out[n-1].hi) > 0 {
				out[n-1].hi = r.hi
			}
			continue
		}
		out = append(out, r)
	}
	return out
}

// LastAddr returns the highest address of prefix p (masked first).
func LastAddr(p netip.Prefix) netip.Addr {
	p = p.Masked()
	b := p.Addr().AsSlice()
	for i := p.Bits(); i < len(b)*8; i++ {
		b[i/8] |= 0x80 >> (i % 8)
	}
	a, _ := netip.AddrFromSlice(b)
	return a
}

// bucket is one token bucket.
type bucket struct {
	tokens float64
	last   int64 // unix nanoseconds of the last refill
}

func (b *bucket) refill(r rate, ns int64) {
	switch d := ns - b.last; {
	case d > 0:
		b.tokens = min(r.burst, b.tokens+float64(d)*r.perNano)
		b.last = ns
	case d < 0:
		// The wall clock stepped back (NTP): re-anchor instead of waiting for it to catch
		// up, which would starve an empty bucket for the length of the step.
		b.last = ns
	}
}

func (b *bucket) take(r rate, ns int64) bool {
	b.refill(r, ns)
	if b.tokens >= 1 {
		b.tokens--
		return true
	}
	return false
}

// source holds the buckets of one source IP.
type source struct {
	newReq, dialog, known bucket
}

func (s *source) idle(f *SourceFilter, ns int64) bool {
	s.newReq.refill(f.newReq, ns)
	s.dialog.refill(f.dialogReq, ns)
	s.known.refill(f.knownReq, ns)
	return s.newReq.tokens >= f.newReq.burst && s.dialog.tokens >= f.dialogReq.burst &&
		s.known.tokens >= f.knownReq.burst
}

// NewSourceFilter returns a filter that allows nothing until Update is called.
func NewSourceFilter(l Limits) *SourceFilter {
	l = l.withDefaults()
	f := &SourceFilter{
		lim:       l,
		newReq:    rate{burst: float64(l.Burst), perNano: l.Rate / float64(time.Second)},
		dialogReq: rate{burst: float64(l.DialogBurst), perNano: l.DialogRate / float64(time.Second)},
		knownReq:  rate{burst: float64(l.KnownBurst), perNano: l.KnownRate / float64(time.Second)},
		buckets:   make(map[netip.Addr]*source),
	}
	f.set.Store(&allowSet{})
	f.overflow = f.fullSource(0)
	return f
}

func (f *SourceFilter) fullSource(ns int64) source {
	return source{
		newReq: bucket{tokens: f.newReq.burst, last: ns},
		dialog: bucket{tokens: f.dialogReq.burst, last: ns},
		known:  bucket{tokens: f.knownReq.burst, last: ns},
	}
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
		s.ranges = append(s.ranges, addrRange{lo: p.Addr(), hi: LastAddr(p)})
	}
	s.ranges = mergeRanges(s.ranges)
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

// Allow is Check(ip, t, now) == Allowed.
func (f *SourceFilter) Allow(ip netip.Addr, t Traffic, now time.Time) bool {
	return f.Check(ip, t, now) == Allowed
}

// Check decides on one packet (or one accepted connection) of kind t from
// ip at now. Every kind, responses included, must come from an allowed
// source. A stray response from an allowed source is dropped as DropStray.
// An allowed source then takes one token from the bucket of t (responses
// take none); without a token the packet is dropped as DropRateLimited.
func (f *SourceFilter) Check(ip netip.Addr, t Traffic, now time.Time) Verdict {
	ip = ip.WithZone("").Unmap()
	if !f.set.Load().contains(ip) { // guard:M2
		return DropUnknown
	}
	switch t {
	case TrafficResponse:
		return Allowed
	case TrafficStray:
		return DropStray
	}
	ns := now.UnixNano()
	f.mu.Lock()
	s := f.buckets[ip]
	if s == nil {
		s = f.newSource(ip, ns)
	}
	var ok bool
	switch t {
	case TrafficDialog:
		ok = s.dialog.take(f.dialogReq, ns)
	case TrafficKnown: // guard:M62 a known dialog's requests take from their own bucket
		ok = s.known.take(f.knownReq, ns)
	default:
		ok = s.newReq.take(f.newReq, ns)
	}
	f.mu.Unlock()
	if ok {
		return Allowed
	}
	return DropRateLimited
}

// newSource is called with f.mu held.
func (f *SourceFilter) newSource(ip netip.Addr, ns int64) *source {
	if len(f.buckets) >= f.lim.MaxTracked {
		f.sweep(ns)
		if len(f.buckets) >= f.lim.MaxTracked {
			return &f.overflow
		}
	}
	s := new(source)
	*s = f.fullSource(ns)
	f.buckets[ip] = s
	return s
}

// sweep drops sources whose buckets are full again: they carry no state
// worth keeping. Called with f.mu held.
func (f *SourceFilter) sweep(ns int64) {
	for ip, s := range f.buckets {
		if s.idle(f, ns) {
			delete(f.buckets, ip)
		}
	}
}
