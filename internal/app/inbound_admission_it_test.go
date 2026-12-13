package app

import (
	"fmt"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// A blind spoofer forges the trunk's source IP and sends INVITEs for a public DID; it never
// sees our 200 and never ACKs, so without inbound admission each INVITE holds a channel for
// the offer and the 32 s ACK wait, and the other consumer's dials get 503 (audit VOIP-3).
// With the unconfirmed-call cap (ADR 0038, here 2 per trunk) the INVITEs beyond it get 503
// and the other consumer can still dial, even with no reservations.
func TestSpoofedInvitesCannotStarveOtherConsumer(t *testing.T) {
	e := newITEdge(t, itConfig{cfg: func(c *config.Config) {
		c.GlobalChannels = 4
		c.InboundUnconfirmedPerTrunk = 2
		for id, cons := range c.Consumers {
			cons.ReservedChannels, cons.MaxChannels = 0, 4
			c.Consumers[id] = cons
		}
	}})
	ag, vc := e.agencyCtl, e.voiceCtl
	e.putTrunk(ag, "carrier", e.trunkSpec())
	e.putTrunk(vc, "carrier", e.trunkSpec())
	offer := e.agency.OfferURLFor("in")
	if code, _, b := raw(t, ag, "PUT", "/v1/dids/+918000000001", api.DidPutRequest{TrunkId: "carrier", OfferUrl: &offer}, nil); code != 201 {
		t.Fatalf("PUT DID: %d %s", code, b)
	}
	e.agency.SetOfferPolicyFor("in", e.agency.Stream(fakeconsumer.StreamOptions{}))

	edge := netip.MustParseAddrPort(e.sipTarget())
	for i := range 4 {
		c, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(e.tr.IP(), 0)))
		if err != nil {
			t.Fatal(err)
		}
		src := c.LocalAddr().(*net.UDPAddr).AddrPort()
		body := "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=audio 40000 RTP/AVP 8\r\na=rtpmap:8 PCMA/8000\r\n"
		inv := fmt.Sprintf("INVITE sip:+918000000001@%s SIP/2.0\r\n"+
			"Via: SIP/2.0/UDP %s;branch=z9hG4bK-spoof-%d;rport\r\n"+
			"From: <sip:+919812300000@%s>;tag=sp%d\r\nTo: <sip:+918000000001@%s>\r\n"+
			"Call-ID: spoof-%d-%d\r\nCSeq: 1 INVITE\r\nMax-Forwards: 70\r\n"+
			"Contact: <sip:x@%s>\r\nContent-Type: application/sdp\r\nContent-Length: %d\r\n\r\n%s",
			edge, src, i, src.Addr(), i, edge.Addr(), i, time.Now().UnixNano(), src, len(body), body)
		if _, err := c.WriteToUDPAddrPort([]byte(inv), edge); err != nil {
			t.Fatal(err)
		}
		_ = c.Close() // the spoofer never sees our replies
	}
	// Wait until the edge has decided every spoofed INVITE: each one is either refused by
	// inbound admission or a live call whose offer the consumer answered "stream" (its 200
	// is never ACKed, so it keeps its channel). A fixed sleep could let the dial below run
	// before slow offers took their channels and pass without the cap.
	offers := func() int {
		n := 0
		for _, ev := range e.agency.Events("") {
			if ev.Offer {
				n++
			}
		}
		return n
	}
	refused := func() int {
		n := 0.0
		for _, limit := range []string{"inbound_unconfirmed_trunk", "inbound_unconfirmed_consumer"} {
			n += max(value(e.scrape(), "sip_limit_refusals_total", `limit="`+limit+`"`), 0)
		}
		return int(n)
	}
	itEventually(t, 10*time.Second, "every spoofed INVITE answered or refused", func() bool {
		o := offers()
		return o+refused() == 4 && e.app.Calls().Active() == o
	})

	e.tr.SetScript("+919800000301", simtrunk.Answer(0))
	code, ec, b := raw(t, vc, "POST", "/v1/calls", itDialReq(e.voice, "carrier", "+919800000301", "v"), nil)
	if code != 201 {
		t.Fatalf("voice-core's outbound call refused (%d %s %s): spoofed INVITEs hold the channels", code, ec, b)
	}
	_, _, _ = raw(t, vc, "DELETE", "/v1/calls/"+callID(t, b), nil, nil)
}
