package control

import (
	"cmp"
	"math"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"
)

// Failed-authentication budget per source (ADR 0041). A source may fail bearer
// authentication authFailureBurst times in a row, and earns one more attempt every
// authFailureRefill (20 a minute). Correct clients never fail, so they never touch it; a
// client with a stale token after a rotation fails at most a few times a minute.
const (
	authFailureBurst  = 20
	authFailureRefill = 3 * time.Second
	// authLimiterMaxSources bounds the limiter's memory. A source whose budget is full again
	// holds no state and is dropped first.
	authLimiterMaxSources = 4096
)

// authLimiter is a token bucket of failed bearer authentications per source address. Only
// failures take from the bucket and only failures are refused when it is empty; a request
// that authenticates is accepted whatever the bucket holds, so a noisy neighbour behind the
// same address (Agency and voice-core sharing a NAT) costs a correct client nothing.
type authLimiter struct {
	now func() time.Time

	mu      sync.Mutex
	sources map[netip.Prefix]authBucket
}

type authBucket struct {
	tokens float64
	at     time.Time
}

func newAuthLimiter(now func() time.Time) *authLimiter {
	return &authLimiter{now: now, sources: make(map[netip.Prefix]authBucket)}
}

// sourceKey is the limiter's key for a request's peer address: the IPv4 address, or the
// IPv6 /64 (one host can use a whole /64). No proxy sits in front of the control API, so
// RemoteAddr is the real peer. An address that does not parse shares one key.
func sourceKey(remoteAddr string) netip.Prefix {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Prefix{}
	}
	a = a.Unmap().WithZone("")
	bits := 32
	if a.Is6() {
		bits = 64
	}
	p, _ := a.Prefix(bits)
	return p
}

// refill returns b's tokens at now (callers hold mu).
func (b authBucket) refill(now time.Time) float64 {
	t := b.tokens + float64(now.Sub(b.at))/float64(authFailureRefill)
	return math.Min(t, authFailureBurst)
}

// retryAfter is the whole seconds until a bucket holding tokens < 1 earns its next attempt
// (at least 1).
func retryAfter(tokens float64) int {
	wait := time.Duration((1 - tokens) * float64(authFailureRefill))
	return max(1, int(math.Ceil(wait.Seconds())))
}

// charge checks and takes one attempt from src's budget in one step, so concurrent
// failures from one source cannot all pass the check before any is charged (review nit
// 12). It reports whether the failure may be answered 401; when it may not, nothing is
// taken and retryAfter is the whole seconds until src earns its next attempt (at least 1).
func (l *authLimiter) charge(src netip.Prefix) (ok bool, retry int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	b, found := l.sources[src]
	if !found {
		if len(l.sources) >= authLimiterMaxSources {
			l.evict(now)
		}
		b = authBucket{tokens: authFailureBurst, at: now}
	}
	t := b.refill(now)
	if t < 1 {
		return false, retryAfter(t)
	}
	l.sources[src] = authBucket{tokens: t - 1, at: now}
	return true, 0
}

// evict makes room in one scan for authLimiterMaxSources/8 sources, so a client failing
// from many new addresses pays for a scan once every few hundred failures, not on each. It
// drops every source whose budget is full again (they hold no state), then, while that is
// not enough, the sources closest to a full budget, the least recent failure among equals.
// A throttled source is forgotten last, so failing from many other addresses does not
// reset its budget (review nit 12). Callers hold mu.
func (l *authLimiter) evict(now time.Time) {
	type candidate struct {
		key    netip.Prefix
		tokens float64
		at     time.Time
	}
	cands := make([]candidate, 0, len(l.sources))
	for k, b := range l.sources {
		t := b.refill(now)
		if t >= authFailureBurst {
			delete(l.sources, k)
			continue
		}
		cands = append(cands, candidate{k, t, b.at})
	}
	excess := len(l.sources) - (authLimiterMaxSources - authLimiterMaxSources/8)
	if excess <= 0 {
		return
	}
	// guard:M57 — evict the sources closest to a full budget first, a throttled one last
	slices.SortFunc(cands, func(x, y candidate) int {
		if c := cmp.Compare(y.tokens, x.tokens); c != 0 {
			return c
		}
		return x.at.Compare(y.at)
	})
	for _, c := range cands[:excess] {
		delete(l.sources, c.key)
	}
}
