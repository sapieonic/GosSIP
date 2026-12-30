package dialog

import (
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sip"
)

// Per-call panic isolation (readiness review S3). A panic on one of a dialog's
// goroutines (its state machine, a transaction reader, its sender) must not
// take the process, and every other call, down with it:
//
//   - The dialog goroutine runs each message contained; transaction readers
//     and sender jobs recover and post the panic to it. So does Layer.Invite
//     from the moment the INVITE may have left (ADR 0046).
//   - The first panic ends the call the edge's way with internal_error: the
//     session gets a terminal TransportError whose Err is the
//     *core.PanicError (it logs and counts it as sip_panics_total{component=
//     "dialog"}), and the dialog sends BYE after answer, CANCEL before
//     (Q.850 41 internal_error), or leaves an inbound INVITE to the session's
//     500. The dialog then carries on as for any ending (linger, late
//     responses).
//   - A second panic drops the dialog at once (its goroutine returns and its
//     event stream closes).
//
// A panic after the call's terminal event has gone (while lingering, or
// after Abandon) has no call left to end: it is only logged.

// panicReason is the Reason of the BYE or CANCEL that ends a dialog after a
// panic.
var panicReason = sip.Q850Reason(41, "internal_error")

// panicMsg is a panic recovered on another goroutine of the dialog.
type panicMsg struct{ pe *core.PanicError }

// step handles one message, recovering a panic in it.
func (d *dialog) step(m any) {
	defer func() {
		if v := recover(); v != nil {
			d.onPanic(core.NewPanicError(core.ComponentDialog, v))
		}
	}()
	d.handle(m)
}

// recoverInto is deferred by the dialog's other goroutines (transaction
// readers): a panic is handed to the dialog goroutine.
func (d *dialog) recoverInto() {
	if v := recover(); v != nil {
		d.panicked(core.NewPanicError(core.ComponentDialog, v))
	}
}

// panicked hands pe to the dialog goroutine; it is only logged when the
// dialog has already ended.
func (d *dialog) panicked(pe *core.PanicError) {
	if !d.post(panicMsg{pe: pe}) {
		pe.Log(d.log, "panic in an ended SIP dialog")
	}
}

// invitePanicked ends the dialog after a panic while its first INVITE was
// handed to the stack. Nobody may be reading that transaction, so waiting for
// its first 1xx before the CANCEL (RFC 3261 §9.1) could be waiting for ever,
// with a phone ringing: the CANCEL goes out now.
func (d *dialog) invitePanicked(pe *core.PanicError) {
	d.post(callMsg{f: func() {
		d.uac.gotProvisional = true
		d.onPanic(pe)
	}})
}

// onPanic ends the dialog after a panic (on the dialog goroutine).
func (d *dialog) onPanic(pe *core.PanicError) {
	d.panics++
	if d.panics > 1 {
		pe.Log(d.log, "panic again in a SIP dialog after a panic; dropping it")
		d.exit = true
		return
	}
	if d.terminal || d.abandoned {
		pe.Log(d.log, "panic in an ended SIP dialog")
		return
	}
	// Logged and counted by the session, which knows the consumer; the
	// stream's terminal event is this one, whatever the ending below reports.
	d.events.push(TransportError{Err: pe, Answered: d.leg != nil})
	d.guarded(func() {
		switch {
		case d.leg != nil:
			_ = d.doBye(panicReason) // waits for the caller's ACK on an inbound call
		case d.uac != nil:
			d.doCancel(panicReason) // deferred to the first 1xx when none came yet
		}
	})
}

// guarded runs f, recovering a panic in it: the dialog is then dropped.
func (d *dialog) guarded(f func()) {
	defer func() {
		if v := recover(); v != nil {
			core.NewPanicError(core.ComponentDialog, v).Log(d.log, "panic while ending a SIP dialog after a panic; dropping it")
			d.exit = true
		}
	}()
	f()
}
