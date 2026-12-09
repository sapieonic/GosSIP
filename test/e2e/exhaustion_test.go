package e2e

import (
	"net/http"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// TestRTPPortExhaustion: with every RTP port pair in use (a range of one pair), a dial is
// refused unsent with a retryable 503 capacity_exceeded (details.limit rtp_ports,
// Retry-After 1) instead of 500, an inbound INVITE gets SIP 503 with Retry-After, both are
// counted in sip_limit_refusals_total{limit="rtp_ports"} (and the INVITE in
// sip_invites_total), and calls succeed again once the pair is free.
func TestRTPPortExhaustion(t *testing.T) {
	t.Parallel()
	slot := nextRTPRange()
	e := newEdge(t, edgeConfig{rtpPorts: config.PortRange{Min: slot.Min, Max: slot.Min + 1}})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.61", DisableTCP: true})
	tr.SetDefaultScript(simtrunk.RingForever())
	e.putTrunk(e.agencyCtl, "sim", trunkSpec(tr, "udp"))
	const did = "+918000000611"
	offer := e.agency.OfferURL()
	if code := putDID(t, e.agencyCtl, did, api.DidPutRequest{TrunkId: "sim", OfferUrl: &offer}); code != http.StatusCreated {
		t.Fatalf("PUT DID: %d", code)
	}
	e.agency.SetOfferPolicy(e.agency.Stream(fakeconsumer.StreamOptions{}))

	// The only pair is taken by a ringing call.
	a := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", "+919836000001", "a"))

	r := dial(t, e.agencyCtl, dialReq(e.agency, "sim", "+919836000002", "b"), "")
	er := expectError(t, r, http.StatusServiceUnavailable, "capacity_exceeded")
	if er.Details["limit"] != "rtp_ports" || er.RetryAfterS == nil || *er.RetryAfterS != 1 || r.header.Get("Retry-After") != "1" {
		t.Errorf("refusal %s, Retry-After %q", r.body, r.header.Get("Retry-After"))
	}
	noInvite(t, tr, "+919836000002")

	before := inviteCount(t, e, "capacity_exceeded")
	snap := snapshotConsumer(e.agency)
	c, err := tr.Dial(ctxT(t, 10*time.Second), simtrunk.DialOptions{Target: e.app.SIPAddr(sip.UDP).String(), To: did, From: "+919812300000"})
	if err != nil {
		t.Fatal(err)
	}
	st, err := c.WaitEnded(ctxT(t, 10*time.Second))
	if err != nil || st.FinalCode != 503 || st.FinalRetryAfter != "1" {
		t.Fatalf("inbound final %d Retry-After %q (%v), want 503 with Retry-After 1", st.FinalCode, st.FinalRetryAfter, err)
	}
	eventually(t, 5*time.Second, "inbound refusal counted", func() bool {
		return inviteCount(t, e, "capacity_exceeded") == before+1
	})
	if got := metricValue(e.metrics(t), "sip_limit_refusals_total", `consumer="agency"`, `limit="rtp_ports"`); got != 2 {
		t.Errorf(`sip_limit_refusals_total{limit="rtp_ports"} = %v, want 2`, got)
	}
	time.Sleep(300 * time.Millisecond) // a stray callback would arrive by now
	assertNothingDelivered(t, e.agency, snap)

	// Once the pair is free again, calls go through.
	e.endAll(t, a.Id)
	var next api.Call
	eventually(t, 10*time.Second, "a dial to succeed after the port pair is freed", func() bool {
		r := dial(t, e.agencyCtl, dialReq(e.agency, "sim", "+919836000003", "c"), "")
		if r.status == http.StatusCreated {
			next = *r.call
			return true
		}
		if r.err == nil || r.err.Code != "capacity_exceeded" {
			t.Fatalf("dial: %d %s", r.status, r.body)
		}
		return false
	})
	e.endAll(t, next.Id)
}
