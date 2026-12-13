package dialog

import (
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/sip"
)

// HasCallID covers outbound and inbound calls, pending ones included,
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

// Known answers by Call-ID and the edge's own tag (the To tag of the peer's in-dialog
// requests): the local From tag of an outbound call, the To tag the edge put on its
// responses to an inbound one (audit DOS-1).
func TestKnownByCallIDAndLocalTag(t *testing.T) {
	t.Parallel()
	e, ch := inboundEnv(t, nil)
	p := newPeer(t, e, sip.UDP)
	od := e.invite(e.target(p.addr, sip.UDP))
	if !e.layer.Known(od.CallID(), od.LocalTag()) || !e.layer.Known(od.CallID(), "") {
		t.Error("outbound dialog not known by its local tag")
	}
	if e.layer.Known(od.CallID(), "forged") || e.layer.Known("", od.LocalTag()) || e.layer.Known("nope", "") {
		t.Error("dialog known by a tag or Call-ID the edge did not issue")
	}
	// KnownBytes, the read filter's form, gives the same answers.
	b := func(s string) []byte { return []byte(s) }
	if !e.layer.KnownBytes(b(od.CallID()), b(od.LocalTag())) || !e.layer.KnownBytes(b(od.CallID()), nil) ||
		e.layer.KnownBytes(b(od.CallID()), b("forged")) || e.layer.KnownBytes(nil, b(od.LocalTag())) ||
		e.layer.KnownBytes(b("nope"), nil) {
		t.Error("KnownBytes disagrees with Known")
	}
	p.nextInvite().send(486, "Busy Here", nil)
	expect[Failed](t, od)

	r := newRawPeer(t, e)
	inv, in := incoming(t, r, ch, callerOffer())
	if !e.layer.Known(inv.CallID().Value(), in.LocalTag()) {
		t.Error("pending inbound dialog not known by its local tag")
	}
	if tag, _ := inv.From().Params.Get("tag"); e.layer.Known(inv.CallID().Value(), tag) {
		t.Error("inbound dialog known by the caller's own tag")
	}
	if err := in.Reject(486, sip.Reason{}); err != nil {
		t.Fatal(err)
	}
}
