package session

import (
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip/dialog"
)

// The RTP stream may latch only from the SDP IP and the trunk's addresses (ADR 0023): the
// session hands the trunk's pinned addresses (and, inbound, the INVITE's source) to every
// SetRemote, including re-INVITEs.
func TestRemoteCarriesTrunkAddresses(t *testing.T) {
	trunkIP := netip.MustParseAddr("203.0.113.9")
	t.Run("outbound", func(t *testing.T) {
		r := newRig(t)
		_, d := r.connect(baseReq())
		d.push(answered(sdp.PCMA, false))
		eventually(t, "remote", func() bool { return len(r.alloc.last().remoteList()) == 1 })
		d.push(dialog.MediaUpdate{Negotiated: answered(sdp.PCMA, true).Negotiated})
		eventually(t, "re-INVITE remote", func() bool { return len(r.alloc.last().remoteList()) == 2 })
		for i, rem := range r.alloc.last().remoteList() {
			if !slices.Equal(rem.AllowedSourceIPs, []netip.Addr{trunkIP}) {
				t.Fatalf("remote %d sources %v", i, rem.AllowedSourceIPs)
			}
		}
	})
	t.Run("inbound", func(t *testing.T) {
		r := newInRig(t)
		d := newFakeInDialog()
		src := netip.MustParseAddrPort("198.51.100.20:5060") // the INVITE came from another trunk host
		d.info.Source = src
		tgt, _ := r.trunks.Target(core.TrunkKey{Consumer: agency, ID: trunkID})
		r.m.AcceptInbound(d, InboundRoute{DID: testDID(""), Trunk: tgt, To: "+918000000001", From: "+919812345678"})
		var oc *offerCall
		select {
		case oc = <-r.offers.calls:
		case <-time.After(5 * time.Second):
			t.Fatal("no offer")
		}
		r.stream(d, oc, streamAnswer())
		rem := r.alloc.last().remoteList()
		if len(rem) != 1 || !slices.Equal(rem[0].AllowedSourceIPs, []netip.Addr{trunkIP, src.Addr()}) {
			t.Fatalf("remotes %+v", rem)
		}
	})
}
