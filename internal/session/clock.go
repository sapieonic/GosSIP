package session

import "time"

// Clock is the time source of the session package: timestamps and the call timers (dial
// response, ring timeout, max duration, drain deadline, view retention). Tests inject a fake
// clock to drive the actor deterministically.
type Clock interface {
	Now() time.Time
	// AfterFunc calls f in its own goroutine after d. f must not block for long.
	AfterFunc(d time.Duration, f func()) Timer
}

// Timer is a timer started by Clock.AfterFunc.
type Timer interface {
	// Stop prevents the timer from firing; it reports whether it was still pending.
	Stop() bool
}

// SystemClock returns the wall clock.
func SystemClock() Clock { return systemClock{} }

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

func (systemClock) AfterFunc(d time.Duration, f func()) Timer { return time.AfterFunc(d, f) }

// stopTimer stops t if it is set and clears it.
func stopTimer(t *Timer) {
	if *t != nil {
		(*t).Stop()
		*t = nil
	}
}
