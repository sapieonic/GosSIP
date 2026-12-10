package auth

import "time"

// Login rate limit of §4.2.
const (
	IPFailures    = 5                // failures from one client address …
	IPWindow      = 10 * time.Minute // … within this window …
	IPLock        = 5 * time.Minute  // … lock that address for this long
	GlobalFails   = 30               // failures from all addresses within GlobalWindow …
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
}

func newLimiter() *limiter { return &limiter{ips: map[string]*ipState{}} }

// lockedLocked reports whether a login from ip must be refused without comparing: the
// address is locked, or every login is (the global ceiling).
func (l *limiter) lockedLocked(ip string, now time.Time) bool {
	if now.Before(l.globalUntil) {
		return true
	}
	s, ok := l.ips[ip]
	return ok && now.Before(s.until)
}

// failLocked records a failed login from ip.
func (l *limiter) failLocked(ip string, now time.Time) {
	l.global = prune(l.global, now.Add(-GlobalWindow))
	l.global = append(l.global, now)
	if len(l.global) >= GlobalFails {
		l.globalUntil = now.Add(GlobalLock)
		l.global = l.global[:0]
	}

	s, ok := l.ips[ip]
	if !ok {
		if len(l.ips) >= MaxLimiterIPs {
			l.evictLocked()
		}
		s = &ipState{}
		l.ips[ip] = s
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
	delete(l.ips, ip)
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

// sweepLocked drops addresses that are neither locked nor have recent failures.
func (l *limiter) sweepLocked(now time.Time) {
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
