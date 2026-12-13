package core

import (
	"sync"
	"time"
	"unicode/utf8"
)

// LogLimiter limits log lines that input from the network can trigger (ADR 0040, ADR
// 0042): a burst of Burst lines, then PerSecond a second. A line it refuses is counted,
// and the next line it allows reports how many were suppressed since the last one. The
// zero value refuses nothing until Burst is set; it is safe for concurrent use.
type LogLimiter struct {
	Burst     float64
	PerSecond float64

	mu         sync.Mutex
	tokens     float64
	last       time.Time
	suppressed int
}

// Allow reports whether a line may be logged at now, and how many lines were refused
// since the last one allowed.
func (l *LogLimiter) Allow(now time.Time) (ok bool, suppressed int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last.IsZero() {
		l.tokens = l.Burst
	} else if d := now.Sub(l.last); d > 0 {
		l.tokens = min(l.Burst, l.tokens+d.Seconds()*l.PerSecond)
	}
	l.last = now
	if l.tokens < 1 {
		l.suppressed++
		return false, 0
	}
	l.tokens--
	suppressed, l.suppressed = l.suppressed, 0
	return true, suppressed
}

// Reset gives the limiter a fresh burst and forgets the suppressed count.
func (l *LogLimiter) Reset() {
	l.mu.Lock()
	l.last, l.tokens, l.suppressed = time.Time{}, 0, 0
	l.mu.Unlock()
}

// TruncateUTF8 returns s cut to at most n bytes on a rune boundary, so that a cut
// string stays valid UTF-8 when s was. It returns s itself when it is short enough.
func TruncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
