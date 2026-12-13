package control

import (
	"math"
	"net"
	"net/netip"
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
	sources map[netip.Prefix]*authBucket
}

type authBucket struct {
	tokens float64
	at     time.Time
}

func newAuthLimiter(now func() time.Time) *authLimiter {
	return &authLimiter{now: now, sources: make(map[netip.Prefix]*authBucket)}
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
func (b *authBucket) refill(now time.Time) float64 {
	t := b.tokens + float64(now.Sub(b.at))/float64(authFailureRefill)
	return math.Min(t, authFailureBurst)
}

// allow reports whether a failure from src may still be answered 401, without charging it.
// When it may not, retryAfter is the whole seconds until it earns its next attempt (at
// least 1). The authenticator uses charge, which checks and charges in one step.
func (l *authLimiter) allow(src netip.Prefix) (ok bool, retryAfter int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.sources[src]
	if b == nil {
		return true, 0
	}
	t := b.refill(l.now())
	if t >= 1 {
		return true, 0
	}
	wait := time.Duration((1 - t) * float64(authFailureRefill))
	return false, max(1, int(math.Ceil(wait.Seconds())))
}

// charge checks and takes one attempt from src's budget in one step, so concurrent
// failures from one source cannot all pass the check before any is charged (review nit
// 12). It reports whether the failure may be answered 401; when it may not, nothing is
// taken and retryAfter is the whole seconds until src earns its next attempt (at least 1).
func (l *authLimiter) charge(src netip.Prefix) (ok bool, retryAfter int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	b := l.sources[src]
	if b == nil {
		if len(l.sources) >= authLimiterMaxSources {
			l.evict(now)
		}
		b = &authBucket{tokens: authFailureBurst, at: now}
		l.sources[src] = b
	}
	t := b.refill(now)
	if t < 1 {
		wait := time.Duration((1 - t) * float64(authFailureRefill))
		return false, max(1, int(math.Ceil(wait.Seconds())))
	}
	b.tokens, b.at = t-1, now
	return true, 0
}

// fail takes one attempt from src's budget, if it has one.
func (l *authLimiter) fail(src netip.Prefix) { _, _ = l.charge(src) }

// evict makes room for one source: it drops every source whose budget is full again (they
// hold no state), and if none is, the one closest to a full budget, the least recent
// failure among equals. A throttled source is forgotten last, so failing from many other
// addresses does not reset its budget (review nit 12). Callers hold mu.
func (l *authLimiter) evict(now time.Time) {
	var (
		victim netip.Prefix
		vb     *authBucket
		vt     float64
	)
	for k, b := range l.sources {
		t := b.refill(now)
		if t >= authFailureBurst {
			delete(l.sources, k)
			continue
		}
		// guard:M57 — evict the source closest to a full budget, never a throttled one first
		if vb == nil || t > vt || t == vt && b.at.Before(vb.at) {
			victim, vb, vt = k, b, t
		}
	}
	if len(l.sources) >= authLimiterMaxSources && vb != nil {
		delete(l.sources, victim)
	}
}
