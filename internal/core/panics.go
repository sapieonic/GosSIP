package core

import (
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync/atomic"
	"time"
)

// Components of a per-call goroutine, as reported in PanicError.Component and the
// component label of sip_panics_total.
const (
	ComponentSession   = "session"   // the call actor
	ComponentMedia     = "media"     // the media bridge
	ComponentRTP       = "rtp"       // an RTP stream's reader, RTCP reader or pacer
	ComponentWS        = "ws"        // a media socket's reader, writer or pinger
	ComponentCallbacks = "callbacks" // a call's callback delivery worker
	ComponentRecorder  = "recorder"  // a recording's writer
	ComponentInbound   = "inbound"   // an inbound offer request
	ComponentDialog    = "dialog"    // a SIP dialog's state machine, transaction readers or sender

	// Goroutines that handle network or disk input outside a call's own goroutines
	// (audit DOS-7, ADR 0042). They count through SetPanicCounter.
	ComponentSIP      = "sip"      // the SIP stack: read filter, request dispatcher, unmatched responses
	ComponentTrunks   = "trunks"   // a trunk's OPTIONS/REGISTER probe or its probe loop
	ComponentRegister = "register" // a trunk's REGISTER loop
	ComponentRecovery = "recovery" // boot recovery of a crashed call (journal)
	ComponentUploader = "uploader" // a recording upload attempt
)

// PanicError is a panic recovered at the entry of a per-call goroutine. The goroutine
// turns it into an ordinary error on its usual error path (a failed socket, a closed
// stream, a finished bridge), so the call that owns it ends with internal_error and the
// rest of the process carries on.
type PanicError struct {
	Component string
	Value     any
	Stack     []byte

	counted atomic.Bool
}

// NewPanicError captures the value of recover() and the stack of the panicking goroutine.
// Call it in the deferred function that recovered.
func NewPanicError(component string, v any) *PanicError {
	return &PanicError{Component: component, Value: v, Stack: debug.Stack()}
}

func (e *PanicError) Error() string { return fmt.Sprintf("panic in %s: %v", e.Component, e.Value) }

// maxPanicText is the most bytes of a panic value a log line keeps: a value built from
// network input must not copy that input into the log in full.
const maxPanicText = 256

// Panic log lines are limited across the process (red team RT-03, ADR 0042): a packet that
// trips a bug, sent at line rate, would otherwise write a full stack at error level for each
// one. A burst of panicLogBurst lines, then panicLogPerSecond a second; the next line logged
// carries suppressed, the number dropped since the last one. Counting is not limited.
const (
	panicLogBurst     = 10
	panicLogPerSecond = 1.0
)

var panicLog = LogLimiter{Burst: panicLogBurst, PerSecond: panicLogPerSecond}

// panicLogNow is the panic log limiter's clock; tests replace it.
var panicLogNow = time.Now

// Log writes the panic with its stack at error level, within the process-wide panic log
// limit. The panic value is cut to at most maxPanicText bytes, on a rune boundary.
func (e *PanicError) Log(log *slog.Logger, msg string, args ...any) {
	if log == nil {
		return
	}
	ok, suppressed := panicLog.Allow(panicLogNow())
	if !ok { // guard:M54 — panic lines are rate-limited
		return
	}
	v := fmt.Sprint(e.Value)
	if cut := TruncateUTF8(v, maxPanicText); len(cut) < len(v) {
		v = cut + "…"
	}
	args = append(args, "component", e.Component, "panic", v, "stack", string(e.Stack))
	if suppressed > 0 {
		args = append(args, "suppressed", suppressed)
	}
	log.Error(msg, args...)
}

// panicCounter is the process-wide counter of panics contained outside a call
// (sip_panics_total with consumer none); see SetPanicCounter.
var panicCounter atomic.Pointer[func(component string)]

// SetPanicCounter sets the function that counts panics contained by Contain and
// PanicError.CountProcess, outside any consumer's call. Process-wide; nil removes it.
func SetPanicCounter(f func(component string)) {
	if f == nil {
		panicCounter.Store(nil)
		return
	}
	panicCounter.Store(&f)
}

// CountProcess counts e once with the process-wide counter (SetPanicCounter).
func (e *PanicError) CountProcess() {
	if f := panicCounter.Load(); f != nil {
		e.Count(*f)
	}
}

// Contained logs and counts a recovered panic of a goroutine that serves no single call
// (CountProcess). It returns the PanicError for the caller's own recovery (an answer, a
// failed outcome), or nil when v is nil.
func Contained(log *slog.Logger, component, msg string, v any) *PanicError {
	if v == nil {
		return nil
	}
	pe := NewPanicError(component, v)
	pe.Log(log, msg)
	pe.CountProcess()
	return pe
}

// Contain is deferred directly at the top of such a goroutine: it recovers a panic, logs
// it and counts it, and the goroutine returns. Use Contained inside a deferred function
// that has more to do.
func Contain(log *slog.Logger, component, msg string) {
	_ = Contained(log, component, msg, recover()) // Contain is the deferred function itself, so recover works here
}

// Guard runs f and returns its result. A panic in f is logged and counted like Contained,
// and Guard returns onPanic's result for it instead: the caller's own recovery (a failed
// attempt, an error outcome).
func Guard[T any](log *slog.Logger, component, msg string, onPanic func(*PanicError) T, f func() T) (out T) {
	defer func() {
		// recover is called directly by this deferred function, so it stops the panic.
		if pe := Contained(log, component, msg, recover()); pe != nil {
			out = onPanic(pe)
		}
	}()
	return f()
}

// Go runs f in a new goroutine that contains a panic in it (Contain): logged, counted,
// and the goroutine returns. done, when not nil, runs last, panic or not: it marks the
// goroutine finished (a WaitGroup's Done), so whoever waits for it also waits for the
// panic to be logged and counted.
func Go(log *slog.Logger, component, msg string, f func(), done func()) {
	go func() {
		if done != nil {
			defer done()
		}
		defer Contain(log, component, msg)
		f()
	}()
}

// Count calls count once per panic, however many places see the error.
func (e *PanicError) Count(count func(component string)) {
	if count != nil && e.counted.CompareAndSwap(false, true) {
		count(e.Component)
	}
}

// AsPanic returns the PanicError in err's chain, if any.
func AsPanic(err error) (*PanicError, bool) {
	var pe *PanicError
	if errors.As(err, &pe) {
		return pe, true
	}
	return nil, false
}
