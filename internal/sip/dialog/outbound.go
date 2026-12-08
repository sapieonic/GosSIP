package dialog

import (
	"github.com/sapieonic/gossip/internal/sip"
)

// OutboundDialog is one outbound call, from the INVITE to its end. Its
// methods are safe for concurrent use and never block on the network.
type OutboundDialog struct {
	d *dialog
}

// Events returns the dialog's event stream (see Event). Read it until it is
// closed, or call Abandon. It is closed right after the terminal event, or
// without one after Abandon or Layer.Close.
func (o *OutboundDialog) Events() <-chan Event { return o.d.events.out }

// CallID returns the dialog's Call-ID.
func (o *OutboundDialog) CallID() string { return o.d.key.callID }

// LocalTag returns our From tag.
func (o *OutboundDialog) LocalTag() string { return o.d.key.localTag }

// Done is closed when the dialog has left the routing table: after its end
// and the linger period (Config.Linger), or at Layer.Close.
func (o *OutboundDialog) Done() <-chan struct{} { return o.d.done }

// Cancel ends an unanswered call with reason in a CANCEL (PA-14). Before
// the first provisional the CANCEL is deferred (RFC 3261 §9.1) and sent as
// soon as one arrives; a final response or Timer B may end the call first.
// The stream ends with Canceled: Code 487 normally, Crossed when a 2xx
// answered anyway (the layer ACKs it and sends BYE with reason), Code 0
// when no final response came within Config.CancelTimeout. If the 2xx was
// already processed when Cancel runs, an Answered event may be queued
// before Canceled{Crossed: true}: once you call Cancel, treat the call as
// never connected. Cancel after the outcome, or twice, does nothing. The
// session's ring timeout is Cancel with the ring_timeout reason.
func (o *OutboundDialog) Cancel(reason sip.Reason) {
	o.d.post(callMsg{f: func() { o.d.doCancel(reason) }})
}

// Abandon gives up on the call without waiting for anything (not_sent,
// failure-mapping §4): the Events channel is closed at once without a
// terminal event, INVITE retransmissions stop, and while the dialog lingers
// a late 1xx gets CANCEL and a late 2xx gets ACK then BYE, both with
// Reason Q.850;cause=102;text="not_sent". After answer it sends BYE.
func (o *OutboundDialog) Abandon() {
	o.d.post(callMsg{f: o.d.doAbandon})
}

// Bye hangs up an answered call with reason. The stream ends with
// ByeCompleted once the BYE has its final response (or none in 64*T1).
// It returns ErrNotAnswered before the 2xx (use Cancel) and ErrTerminated
// when the dialog has already ended or Bye was called.
func (o *OutboundDialog) Bye(reason sip.Reason) error {
	errc := make(chan error, 1)
	if !o.d.post(callMsg{f: func() { errc <- o.d.doBye(reason) }}) {
		return ErrTerminated
	}
	select {
	case err := <-errc:
		return err
	case <-o.d.done:
		select {
		case err := <-errc:
			return err
		default:
			return ErrTerminated
		}
	}
}

func (d *dialog) doBye(reason sip.Reason) error {
	switch {
	case d.terminal || d.abandoned || d.userBye:
		return ErrTerminated
	case d.leg == nil:
		return ErrNotAnswered
	}
	d.userBye = true
	if p := d.pendingIn; p != nil && p.initial {
		// Inbound, before the caller's ACK: the BYE waits for it (RFC 3261 §15).
		d.uas.byeOnAck = &reason
		for _, k := range []timerKind{tTCPCheck, tSessionExpiry, tRefresh, tRefreshRetry, tRefreshGuard} {
			d.disarm(k)
		}
		return nil
	}
	d.stopCallTimers()
	d.pendingIn = nil
	d.sendBye(reason)
	return nil
}
