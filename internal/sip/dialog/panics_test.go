package dialog

import (
	"context"
	"net/netip"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/testutil"
)

// panicTx is a client transaction whose reader panics.
type panicTx struct{ siplib.ClientTransaction }

func (panicTx) Responses() <-chan *siplib.Response { panic("injected panic reading a transaction") }

// expectPanicEnd checks the stream ends with a TransportError carrying the
// dialog's panic.
func expectPanicEnd(t *testing.T, od eventSource, answered bool) {
	t.Helper()
	te := expect[TransportError](t, od)
	pe, ok := core.AsPanic(te.Err)
	if !ok || pe.Component != core.ComponentDialog || te.Answered != answered {
		t.Fatalf("TransportError %+v (panic %v), want a %q panic, answered %v", te, ok, core.ComponentDialog, answered)
	}
	expectClosed(t, od)
}

// A panic on any goroutine of one dialog (its state machine, a transaction
// reader, its sender) ends only that call: the session gets a terminal
// TransportError carrying the panic, the trunk a BYE with Q.850 41
// internal_error, and another call on the layer carries on (readiness S3).
func TestDialogPanicEndsOnlyThatCall(t *testing.T) {
	cases := []struct {
		name  string
		panic func(d *dialog)
	}{
		{"state_machine", func(d *dialog) { d.post(callMsg{f: func() { panic("injected panic in the dialog") }}) }},
		{"sender", func(d *dialog) { d.send.do(func() { panic("injected panic in the sender") }) }},
		{"transaction_reader", func(d *dialog) { go d.readTx(kindBye, nil, panicTx{}) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, nil)
			p := newPeer(t, e, sip.UDP)
			od, _, _ := answered(t, e, p)
			other, _, _ := answered(t, e, p)
			tc.panic(od.d)
			expectPanicEnd(t, od, true)
			bye := p.nextReq(siplib.BYE)
			if bye.CallID().Value() != od.CallID() {
				t.Fatalf("BYE for %s, want %s", bye.CallID().Value(), od.CallID())
			}
			if got := header(bye, "Reason"); got != `Q.850;cause=41;text="internal_error"` {
				t.Errorf("BYE Reason %q", got)
			}
			// The other call is untouched and ends normally.
			if err := other.Bye(sip.Q850Reason(16, "consumer_hangup")); err != nil {
				t.Fatal(err)
			}
			if c := expect[ByeCompleted](t, other); c.Code != 200 {
				t.Fatalf("other call ByeCompleted %+v", c)
			}
		})
	}
}

// Before answer the panicking dialog CANCELs its INVITE.
func TestDialogPanicBeforeAnswerCancels(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	p := newPeer(t, e, sip.UDP)
	od := e.invite(e.target(p.addr, sip.UDP))
	ic := p.nextInvite()
	cancels := make(chan *siplib.Request, 1)
	ic.tx.OnCancel(func(r *siplib.Request) { cancels <- r })
	ic.send(180, "Ringing", nil)
	expect[Provisional](t, od)
	od.d.post(callMsg{f: func() { panic("injected panic in the dialog") }})
	expectPanicEnd(t, od, false)
	select {
	case c := <-cancels:
		if got := header(c, "Reason"); got != `Q.850;cause=41;text="internal_error"` {
			t.Errorf("CANCEL Reason %q", got)
		}
	case <-time.After(waitTimeout):
		t.Fatal("no CANCEL")
	}
}

// A second panic, while the dialog ends after the first, drops it at once
// instead of lingering.
func TestDialogPanicTwiceDropsIt(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config) { c.Linger = time.Minute })
	p := newPeer(t, e, sip.UDP)
	od, _, _ := answered(t, e, p)
	boom := callMsg{f: func() { panic("injected panic in the dialog") }}
	od.d.post(boom)
	expectPanicEnd(t, od, true)
	p.nextReq(siplib.BYE)
	od.d.post(boom)
	select {
	case <-od.Done():
	case <-time.After(waitTimeout):
		t.Fatal("dialog still running after a second panic")
	}
	if known(e.layer, od.CallID()) {
		t.Fatal("dropped dialog still in the routing table")
	}
}

// A panic in the inbound handler (the goroutine that routes a new call: Router.Route in
// the app) answers the caller 500 and leaves the layer serving (audit DOS-7).
func TestInboundHandlerPanicAnswers500(t *testing.T) {
	t.Parallel()
	n := testutil.CountPanics(t, core.ComponentInbound)
	e := newEnv(t, nil)
	e.layer.SetInbound(func(*InboundDialog) { panic("injected inbound handler panic") })
	r := newRawPeer(t, e)
	inv := r.newInvite("panic-inbound@x", callerOffer())
	r.send(inv)
	for {
		res := r.nextResponse()
		if res.StatusCode < 200 {
			continue
		}
		if res.StatusCode != 500 {
			t.Fatalf("final %d, want 500", res.StatusCode)
		}
		break
	}
	if n.Load() != 1 {
		t.Fatalf("%d inbound panics counted, want 1", n.Load())
	}
	ch := make(chan *InboundDialog, 1)
	e.layer.SetInbound(func(i *InboundDialog) { ch <- i })
	_, in := incoming(t, newRawPeer(t, e), ch, callerOffer())
	if err := in.Reject(486, sip.Reason{}); err != nil {
		t.Fatal(err)
	}
}

// panicNet panics in request, before or after the request has left.
type panicNet struct {
	*scriptNet
	after bool
	done  bool // only the INVITE panics; used from one goroutine at a time
}

func (n *panicNet) request(ctx context.Context, t sip.Transport, req *siplib.Request) (siplib.ClientTransaction, error) {
	if n.done || req.Method != siplib.INVITE {
		return n.scriptNet.request(ctx, t, req)
	}
	n.done = true
	if n.after {
		if _, err := n.scriptNet.request(ctx, t, req); err != nil {
			return nil, err
		}
	}
	panic("injected panic sending the INVITE")
}

// TestInvitePanicReturnsTheDialog: when sending the INVITE panics it may have left all the
// same, so Invite must not look like "nothing was sent" (the consumer would dial again) and
// must not leave the callee's phone ringing: the dialog comes back, sends its CANCEL without
// waiting for a 1xx nobody reads, and ends its stream with the panic (ADR 0046).
func TestInvitePanicReturnsTheDialog(t *testing.T) {
	for name, after := range map[string]bool{"before the INVITE left": false, "after the INVITE left": true} {
		t.Run(name, func(t *testing.T) {
			n := &panicNet{scriptNet: newScriptNet(), after: after}
			clock := newFakeClock()
			l, err := newLayer(n, Config{Logger: testLogger(), Clock: clock, T1: testT1, T2: testT2})
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			od, err := l.Invite(context.Background(), Target{Addrs: []netip.Addr{loopback}, Transport: sip.UDP}, params())
			if err != nil || od == nil {
				t.Fatalf("Invite = %v, %v", od, err)
			}
			want := []siplib.RequestMethod{siplib.CANCEL}
			if after {
				want = []siplib.RequestMethod{siplib.INVITE, siplib.CANCEL}
			}
			var invite *siplib.Request
			for _, m := range want {
				select {
				case tx := <-n.reqs:
					if tx.req.Method != m {
						t.Fatalf("sent %s, want %s", tx.req.Method, m)
					}
					if m == siplib.INVITE {
						invite = tx.req
					} else if invite != nil && (tx.req.Via().Params.String() != invite.Via().Params.String() || tx.req.CallID().Value() != invite.CallID().Value()) {
						t.Errorf("the CANCEL does not match the INVITE:\n%s\n%s", tx.req, invite)
					}
				case <-time.After(waitTimeout):
					t.Fatalf("no %s", m)
				}
			}
			clock.Advance(time.Minute) // nobody answers the CANCEL
			expectPanicEnd(t, od, false)
		})
	}
}
