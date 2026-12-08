package dialog

import (
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/sip"
)

// HasCallID covers outbound and inbound dialogs, pending ones included,
// until they leave the routing table.
func TestHasCallID(t *testing.T) {
	t.Parallel()
	e, ch := inboundEnv(t, nil)
	if e.layer.HasCallID("") || e.layer.HasCallID("nope") {
		t.Fatal("unknown Call-ID reported")
	}

	// Outbound: from Invite on, before any response.
	p := newPeer(t, e, sip.UDP)
	od := e.invite(e.target(p.addr, sip.UDP))
	if !e.layer.HasCallID(od.CallID()) {
		t.Error("pending outbound dialog not reported")
	}
	ic := p.nextInvite()
	ic.send(486, "Busy Here", nil)
	expect[Failed](t, od)
	waitFor(t, func() bool { return !e.layer.HasCallID(od.CallID()) })

	// Inbound: as soon as the handler has it, before Accept or Reject.
	r := newRawPeer(t, e)
	inv, in := incoming(t, r, ch, callerOffer())
	if !e.layer.HasCallID(inv.CallID().Value()) {
		t.Error("pending inbound dialog not reported")
	}
	if err := in.Reject(486, sip.Reason{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-in.Done():
	case <-time.After(waitTimeout):
		t.Fatal("inbound dialog never left the table")
	}
	if e.layer.HasCallID(inv.CallID().Value()) {
		t.Error("ended inbound dialog still reported")
	}
}
