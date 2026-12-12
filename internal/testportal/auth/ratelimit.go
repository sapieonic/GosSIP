package auth

import (
	"net/netip"
	"time"
)

// Login rate limit of §4.2. An IPv6 client is counted per /64 (one host usually holds a
// whole /64, so per /128 it could rotate addresses and reach the global ceiling alone).
const (
	IPFailures    = 5                // failures from one client address (IPv6: /64) …
	IPWindow      = 10 * time.Minute // … within this window …
	IPLock        = 5 * time.Minute  // … lock that address for this long
	IPv6Prefix    = 64               // IPv6 addresses are counted per this prefix
	GlobalFails   = 100              // failures from all addresses within GlobalWindow …
	GlobalWindow  = time.Minute      // …
	GlobalLock    = time.Minute      // … lock every login for this long
	MaxLimiterIPs = 10000            // tracked addresses; the least recently seen is dropped
)

type ipState struct {
	fails []time.Time // within IPWindow, at most IPFailures
	until time.Time   // locked until
	last  time.Time
}

// limiter counts failed logins. Not safe for concurrent use: the SessionManager's mutex
// guards it (methods end in Locked).
type limiter struct {
	ips         map[string]*ipState
	global      []time.Time // failures within GlobalWindow, at most GlobalFails
	globalUntil time.Time
	// trusted holds the addresses (limitKey) that signed in successfully, with the time of
	// the last success. Within trustFor of it the global lock does not apply to them (an
	// attacker inside the tester CIDRs cannot lock the testers out); their own per-address
	// lock still does. At most MaxLimiterIPs.
	trusted  map[string]time.Time
	trustFor time.Duration
}

func newLimiter(trustFor time.Duration) *limiter {
	return &limiter{ips: map[string]*ipState{}, trusted: map[string]time.Time{}, trustFor: trustFor}
}

// limitKey is the key an address is counted under: an IPv4 address as it is, an IPv6
// address as its /64. Anything else (not an address) as it is.
func limitKey(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	a = a.Unmap()
	if a.Is4() {
		return a.String()
	}
	p, err := a.WithZone("").Prefix(IPv6Prefix)
	if err != nil {
		return ip
	}
	return p.String()
}

// lockedLocked reports whether a login from ip must be refused without comparing: the
// address is locked, or every login is (the global ceiling) and the address has not signed
// in successfully within trustFor.
func (l *limiter) lockedLocked(ip string, now time.Time) bool {
	k := limitKey(ip)
	if now.Before(l.globalUntil) && !l.trustedLocked(k, now) {
		return true
	}
	s, ok := l.ips[k]
	return ok && now.Before(s.until)
}

// trustedLocked reports whether the address k signed in successfully within trustFor.
func (l *limiter) trustedLocked(k string, now time.Time) bool {
	at, ok := l.trusted[k]
	return ok && now.Before(at.Add(l.trustFor))
}

// failLocked records a failed login from ip.
func (l *limiter) failLocked(ip string, now time.Time) {
	l.global = prune(l.global, now.Add(-GlobalWindow))
	l.global = append(l.global, now)
	if len(l.global) >= GlobalFails {
		l.globalUntil = now.Add(GlobalLock)
		l.global = l.global[:0]
	}

	k := limitKey(ip)
	s, ok := l.ips[k]
	if !ok {
		if len(l.ips) >= MaxLimiterIPs {
			l.evictLocked()
		}
		s = &ipState{}
		l.ips[k] = s
	}
	s.last = now
	s.fails = prune(s.fails, now.Add(-IPWindow))
	s.fails = append(s.fails, now)
	if len(s.fails) >= IPFailures {
		s.until = now.Add(IPLock)
		s.fails = s.fails[:0]
	}
}

// okLocked forgets ip's failures after a good login, and gives back the global failure that
// Login reserved for it at now.
func (l *limiter) okLocked(ip string, now time.Time) {
	k := limitKey(ip)
	delete(l.ips, k)
	if _, ok := l.trusted[k]; !ok && len(l.trusted) >= MaxLimiterIPs {
		var oldest string
		var at time.Time
		for t, ts := range l.trusted {
			if oldest == "" || ts.Before(at) {
				oldest, at = t, ts
			}
		}
		delete(l.trusted, oldest)
	}
	l.trusted[k] = now
	for i := len(l.global) - 1; i >= 0; i-- {
		if l.global[i].Equal(now) {
			l.global = append(l.global[:i], l.global[i+1:]...)
			break
		}
	}
}

// evictLocked drops the least recently seen address.
func (l *limiter) evictLocked() {
	var oldest string
	var at time.Time
	first := true
	for ip, s := range l.ips {
		if first || s.last.Before(at) {
			oldest, at, first = ip, s.last, false
		}
	}
	delete(l.ips, oldest)
}

// sweepLocked drops addresses that are neither locked nor have recent failures, and
// trusted addresses whose last success is older than trustFor.
func (l *limiter) sweepLocked(now time.Time) {
	for k := range l.trusted {
		if !l.trustedLocked(k, now) {
			delete(l.trusted, k)
		}
	}
	for ip, s := range l.ips {
		s.fails = prune(s.fails, now.Add(-IPWindow))
		if len(s.fails) == 0 && !now.Before(s.until) {
			delete(l.ips, ip)
		}
	}
}

// prune drops the times at or before cutoff (ts is in time order).
func prune(ts []time.Time, cutoff time.Time) []time.Time {
	i := 0
	for i < len(ts) && !ts[i].After(cutoff) {
		i++
	}
	return append(ts[:0], ts[i:]...)
}
