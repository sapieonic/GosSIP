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
	case !c.replied && c.pre1xx != nil:
		// The step that panicked was ending an attempt that failed before any 1xx: its
		// outcome is known, so finish that.
		c.endPre1xx(*c.pre1xx)
	case !c.replied && !c.inviteTried:
		c.endPre1xx(Pre1xx{Transport: TransportError}) // the INVITE was not sent
	case c.events == nil:
		// No dialog will tell of its end, so there is nothing to wait for. Usually
		// UAC.Invite panicked and there is no dialog at all; not_sent would tell the consumer
		// that dialling again is safe. (dialog.Layer contains its own panics once the INVITE
		// may have left, and ends that call itself.)
		c.failDial(nil)
		c.decideRemote(c.internalEnding(), ws.StopSystemShutdown)
		c.guarded(c.endDialog)
		c.finish()
	case c.decided:
		// The panic may have come between deciding the end and the BYE or CANCEL. Without
		// one the trunk leg would live on with nobody to end it; a second one does nothing.
		c.guarded(c.endDialog)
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

// dialFailed is Dial's error for a call that failed in the edge: internal_error, which says
// whether an INVITE can be ruled out. If not, it names the call, so that the control API
// keeps the outcome under the request's Idempotency-Key and the consumer can look it up.
func (c *call) dialFailed(pe *core.PanicError) *Error {
	var cause error
	if pe != nil {
		cause = pe
	}
	e := internalError("call failed", cause)
	if c.inviteTried { // guard:M70 a failure after the INVITE is never one the key may repeat
		e.MaybeSent = true
		e.Details = map[string]any{"call_id": c.e.id}
	}
	return e
}

// failDial answers Dial with dialFailed, if it still waits. The consumer then hears of the
// call's end from the hangup callback, which needs its routing, and an outcome of its own
// even when a failure before the first 1xx (which has no callback) had been decided. Before
// the INVITE the answer names no call, so there is no callback about one either.
func (c *call) failDial(pe *core.PanicError) {
	if c.replied {
		return
	}
	c.replyDial(dialResult{err: c.dialFailed(pe)})
	c.decided, c.pre1xx = false, nil
	if !c.inviteTried {
		c.finalSent = true
		return
	}
	c.guarded(c.beginCallbacks)
}

// endDialog sends the final response, BYE or CANCEL of internal_error, if there is a dialog
// that still needs one: the dialog refuses or ignores a second one, and one after its end.
func (c *call) endDialog() {
	if c.dlg == nil {
		return
	}
	reason := sip.Q850Reason(41, "internal_error")
	if c.in2 != nil && !c.answered && !c.in2.accepted { // guard:M73 an unanswered INVITE gets a final response
		// An INVITE without a final response cannot be ended with a BYE: the caller would
		// hear ringing until its own timer ends the call.
		if c.rejectPanicked() {
			return
		}
		// Refused: the caller has cancelled, or the panic came right after our 200.
	}
	if c.answered || c.in2 != nil {
		_ = c.dlg.Bye(reason)
		return
	}
	c.dlg.Cancel(reason)
}

// rejectPanicked answers an inbound INVITE with the response its ending had chosen, or 500,
// and reports whether it was sent.
func (c *call) rejectPanicked() bool {
	code := c.sipFinal
	if code == 0 {
		code = 500
	}
	if err := c.in2.dlg.Reject(code, sip.Reason{}); err != nil {
		return false
	}
	c.sipFinal = code
	c.countFinal(code, nil)
	return true
}

// abort releases a call that could not end cleanly after a panic: every step runs
// guarded, Dial gets an answer, and the actor retires.
func (c *call) abort(pe *core.PanicError) {
	c.log.Error("call could not end cleanly after a panic; releasing it")
	c.failDial(pe)
	c.guarded(func() { c.decideRemote(c.internalEnding(), ws.StopSystemShutdown) })
	c.guarded(c.unjournal) // the BYE below ends the dialog: a restart must not end it again
	// If Delete panicked once more the entry stays, and the next start ends the call again.
	// finish must not try it a third time: it would never get to the final callback, which
	// the consumer needs now, not at the next start.
	c.journaled = false
	c.guarded(c.endDialog)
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
