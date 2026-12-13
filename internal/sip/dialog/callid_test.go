package dialog

import (
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/sip"
)

// known is the layer's lookup by Call-ID alone.
func known(l *Layer, callID string) bool { return l.KnownBytes([]byte(callID), nil) }

// knownTag is the layer's lookup by Call-ID and local tag.
func knownTag(l *Layer, callID, localTag string) bool {
	return l.KnownBytes([]byte(callID), []byte(localTag))
}

// The lookup by Call-ID covers outbound and inbound calls, pending ones included,
// until they leave the routing table.
func TestKnownByCallID(t *testing.T) {
	t.Parallel()
	e, ch := inboundEnv(t, nil)
	if known(e.layer, "") || known(e.layer, "nope") {
		t.Fatal("unknown Call-ID reported")
	}

	// Outbound: from Invite on, before any response.
	p := newPeer(t, e, sip.UDP)
	od := e.invite(e.target(p.addr, sip.UDP))
	if !known(e.layer, od.CallID()) {
		t.Error("pending outbound dialog not reported")
	}
	ic := p.nextInvite()
	ic.send(486, "Busy Here", nil)
	expect[Failed](t, od)
	waitFor(t, func() bool { return !known(e.layer, od.CallID()) })

	// Inbound: as soon as the handler has it, before Accept or Reject.
	r := newRawPeer(t, e)
	inv, in := incoming(t, r, ch, callerOffer())
	if !known(e.layer, inv.CallID().Value()) {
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
	if known(e.layer, inv.CallID().Value()) {
		t.Error("ended inbound dialog still reported")
	}
}

// KnownBytes answers by Call-ID and the edge's own tag (the To tag of the peer's in-dialog
// requests): the local From tag of an outbound call, the To tag the edge put on its
// responses to an inbound one (audit DOS-1).
func TestKnownByCallIDAndLocalTag(t *testing.T) {
	t.Parallel()
	e, ch := inboundEnv(t, nil)
	p := newPeer(t, e, sip.UDP)
	od := e.invite(e.target(p.addr, sip.UDP))
	if !knownTag(e.layer, od.CallID(), od.LocalTag()) || !knownTag(e.layer, od.CallID(), "") {
		t.Error("outbound dialog not known by its local tag")
	}
	if knownTag(e.layer, od.CallID(), "forged") || knownTag(e.layer, "", od.LocalTag()) || knownTag(e.layer, "nope", "") {
		t.Error("dialog known by a tag or Call-ID the edge did not issue")
	}
	p.nextInvite().send(486, "Busy Here", nil)
	expect[Failed](t, od)

	r := newRawPeer(t, e)
	inv, in := incoming(t, r, ch, callerOffer())
	if !knownTag(e.layer, inv.CallID().Value(), in.LocalTag()) {
		t.Error("pending inbound dialog not known by its local tag")
	}
	if tag, _ := inv.From().Params.Get("tag"); knownTag(e.layer, inv.CallID().Value(), tag) {
		t.Error("inbound dialog known by the caller's own tag")
	}
	if err := in.Reject(486, sip.Reason{}); err != nil {
		t.Fatal(err)
	}
}
