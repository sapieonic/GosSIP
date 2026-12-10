package session

import (
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/ws"
)

// Per-call panic isolation (readiness review S3). A panic in one call's goroutines must
// not take the process, and every other call, down with it:
//
//   - The actor runs each step contained: a panic is logged with its stack, counted
//     (sip_panics_total{component="session"}) and the call ends the edge's way with
//     internal_error (failure-mapping rule 1: CANCEL before answer, BYE after), its
//     resources released as for any other ending. A second panic while it ends aborts the
//     call: every release step runs guarded and the actor retires.
//   - The goroutines the actor starts (socket dial, bridge, inbound offer) recover into
//     a *core.PanicError on their result channel.
//   - The RTP stream and the media socket recover in their own goroutines and close
//     themselves with a *core.PanicError (rtp.Stream.Err, ws.Conn.Err); the bridge then
//     stops, and the call ends with internal_error when the error reaches the actor.
//   - The SIP dialog recovers on its own goroutines, sends its BYE or CANCEL and reports
//     the panic in its terminal TransportError (onDialogPanic).
//   - The callback worker and the recording writer contain their panics themselves (the
//     event, or the recording, is lost; the call carries on).

// contained runs one step of the actor, recovering a panic in it.
func (c *call) contained(step func()) {
	defer func() {
		if v := recover(); v != nil {
			c.onActorPanic(core.NewPanicError(core.ComponentSession, v))
		}
	}()
	step()
}

// guarded runs f and reports whether it returned without panicking; a panic is logged.
func (c *call) guarded(f func()) (ok bool) {
	defer func() {
		if v := recover(); v != nil {
			core.NewPanicError(core.ComponentSession, v).Log(c.log, "panic while ending a call after a panic")
			ok = false
		}
	}()
	f()
	return true
}

// reportPanic logs pe against this call and counts it once.
func (c *call) reportPanic(pe *core.PanicError, msg string) {
	pe.Log(c.log, msg)
	pe.Count(func(component string) { c.m.d.Metrics.Panic(string(c.cons.ID), component) })
}

// internalEnding is the internal_error ending for the call's state.
func (c *call) internalEnding() Ending {
	if c.answered {
		return EndInternalErrorAfterAnswer
	}
	return EndInternalErrorBeforeAnswer
}

// onActorPanic ends the call after a panic in the actor.
func (c *call) onActorPanic(pe *core.PanicError) {
	c.reportPanic(pe, "panic in call; ending it with internal_error")
	c.panics++
	if c.finished {
		return
	}
	if c.panics > 1 || !c.guarded(c.endInternalError) {
		c.abort(pe)
	}
}

// endInternalError starts ending the call with internal_error, or finishes it at once
// when it was already ending (the step that panicked may have been its finish).
func (c *call) endInternalError() {
	switch {
	case c.dlg == nil:
		// The INVITE was not sent.
		if !c.replied {
			c.endPre1xx(Pre1xx{Transport: TransportError})
			return
		}
		c.decideRemote(c.internalEnding(), ws.StopSystemShutdown)
		c.finish()
	case c.decided:
		c.finish()
	case !c.replied:
		// Before Dial has its answer: the call exists from now on (201) and is cancelled
		// at once (the dialog sends CANCEL at the first 1xx).
		c.firstResponse(nil)
		c.applyLocal(EndInternalErrorBeforeAnswer)
	default:
		c.applyLocal(c.internalEnding())
	}
}

// abort releases a call that could not end cleanly after a panic: every step runs
// guarded, Dial gets an answer, and the actor retires.
func (c *call) abort(pe *core.PanicError) {
	c.log.Error("call could not end cleanly after a panic; releasing it")
	c.decideRemote(c.internalEnding(), ws.StopSystemShutdown)
	if !c.replied {
		c.replied = true
		c.dialReply <- dialResult{err: internalError("call failed", pe)}
	}
	c.guarded(c.unjournal) // the BYE below ends the dialog: a restart must not end it again
	if c.dlg != nil {
		reason := sip.Q850Reason(41, "internal_error")
		c.guarded(func() {
			if c.answered || c.in2 != nil {
				_ = c.dlg.Bye(reason)
			} else {
				c.dlg.Cancel(reason)
			}
		})
	}
	c.guarded(c.mediaCancel)
	if c.guarded(c.finish) && c.finished {
		return
	}
	c.guarded(func() { _ = c.stream.Close() })
	c.guarded(c.lease.Release)
	if !c.finished {
		c.guarded(c.retire)
		c.finished = true
	}
}

// endOnPanic ends the call with internal_error when err carries a panic recovered in one
// of the call's goroutines (socket dial, bridge, RTP stream, media socket, offer), and
// reports whether it did.
func (c *call) endOnPanic(err error) bool {
	pe, ok := core.AsPanic(err)
	if !ok {
		return false
	}
	c.reportPanic(pe, "panic in a call's goroutine; ending it with internal_error")
	if c.decided {
		return true
	}
	if c.in2 != nil && !c.answered && !c.in2.accepted {
		c.rejectWith(EndInternalErrorBeforeAnswer, 500)
		return true
	}
	c.applyLocal(c.internalEnding())
	return true
}

// onDialogPanic ends the call with internal_error when its SIP dialog reports that one of
// its goroutines panicked (a TransportError carrying a *core.PanicError; the dialog has
// sent its BYE or CANCEL, or leaves an inbound INVITE to our 500), and reports whether
// it did.
func (c *call) onDialogPanic(ev dialog.Event) bool {
	te, ok := ev.(dialog.TransportError)
	if !ok {
		return false
	}
	pe, ok := core.AsPanic(te.Err)
	if !ok {
		return false
	}
	c.reportPanic(pe, "panic in the call's SIP dialog; ending it with internal_error")
	c.endInternalError()
	return true
}

// recoverInto is deferred by a goroutine the actor starts: a panic becomes a
// *core.PanicError handed to deliver (the goroutine's result channel).
func recoverInto(component string, deliver func(error)) {
	if v := recover(); v != nil {
		deliver(core.NewPanicError(component, v))
	}
}

// streamPanic is the panic that closed the call's RTP stream, if any.
func (c *call) streamPanic() error {
	if s, ok := c.stream.(interface{ Err() error }); ok {
		return s.Err()
	}
	return nil
}
