package core

import (
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync/atomic"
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

// Log writes the panic with its stack at error level.
func (e *PanicError) Log(log *slog.Logger, msg string, args ...any) {
	if log == nil {
		return
	}
	args = append(args, "component", e.Component, "panic", fmt.Sprint(e.Value), "stack", string(e.Stack))
	log.Error(msg, args...)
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
