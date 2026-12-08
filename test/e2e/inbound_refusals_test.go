package e2e

import (
	"net/http"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// consumerSnapshot is what a fake consumer had received at one moment: every call id it
// saw a delivery attempt for, and how many offers it accepted.
type consumerSnapshot struct {
	calls  map[string]bool
	offers int
}

func snapshotConsumer(fc *fakeconsumer.Consumer) consumerSnapshot {
	s := consumerSnapshot{calls: map[string]bool{}}
	for _, d := range fc.Deliveries("") {
		s.calls[d.CallID] = true
	}
	for _, e := range fc.Events("") {
		if e.Offer {
			s.offers++
		}
	}
	return s
}

// assertNothingDelivered fails when fc received an offer or a delivery for a call it did
// not know at before (a refused INVITE must create no call and send nothing).
func assertNothingDelivered(t *testing.T, fc *fakeconsumer.Consumer, before consumerSnapshot) {
	t.Helper()
	after := snapshotConsumer(fc)
	if after.offers != before.offers {
		t.Errorf("%s: offers %d → %d after a refused INVITE", fc.ID(), before.offers, after.offers)
	}
	for _, d := range fc.Deliveries("") {
		if !before.calls[d.CallID] {
			t.Errorf("%s: delivery after a refused INVITE: %s %s (offer %v)", fc.ID(), d.Event, d.CallID, d.Offer)
		}
	}
}

// inviteCount reads sip_invites_total{direction="inbound",result} (0 before the first).
func inviteCount(t *testing.T, e *edge, result string) float64 {
	t.Helper()
	return max(metricValue(e.metrics(t), "sip_invites_total", `direction="inbound"`, `result="`+result+`"`), 0)
}

// TestInboundRefusals: an INVITE the router refuses (unknown number 404, a DID on a trunk
// the source does not match 403, a source that matches no trunk 403) is counted in
// sip_invites_total{direction="inbound",result} and reaches no consumer: no offer, no
// callback, no call.
func TestInboundRefusals(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{})
	target := e.app.SIPAddr(sip.UDP).String()
	agencyTrunk := newTrunk(t, simtrunk.Options{IP: "127.0.0.41", DisableTCP: true})
	voiceTrunk := newTrunk(t, simtrunk.Options{IP: "127.0.0.42", DisableTCP: true})
	e.putTrunk(e.agencyCtl, "carrier", trunkSpec(agencyTrunk, "udp"))
	e.putTrunk(e.voiceCtl, "voice-carrier", trunkSpec(voiceTrunk, "udp"))

	// Every consumer has an offer policy that would take the call, so a refusal is the
	// router's doing and not the consumer's.
	for _, fc := range []*fakeconsumer.Consumer{e.agency, e.voice} {
		fc.SetOfferPolicy(fc.Stream(fakeconsumer.StreamOptions{}))
	}
	voiceOffer := e.voice.OfferURL()
	if code := putDID(t, e.voiceCtl, "+918000000202", api.DidPutRequest{TrunkId: "voice-carrier", OfferUrl: &voiceOffer}); code != http.StatusCreated {
		t.Fatalf("PUT voice DID: %d", code)
	}

	// refused dials number from tr and checks the final code, the metric and that neither
	// consumer heard of it.
	refused := func(t *testing.T, tr *simtrunk.Trunk, number string, code int, result string) {
		t.Helper()
		before := inviteCount(t, e, result)
		agency, voice := snapshotConsumer(e.agency), snapshotConsumer(e.voice)
		c, err := tr.Dial(ctxT(t, 10*time.Second), simtrunk.DialOptions{Target: target, To: number, From: "+919812300000"})
		if err != nil {
			t.Fatal(err)
		}
		st, err := c.WaitEnded(ctxT(t, 10*time.Second))
		if err != nil || st.FinalCode != code {
			t.Fatalf("final %d %v, want %d", st.FinalCode, err, code)
		}
		eventually(t, 5*time.Second, "sip_invites_total result="+result, func() bool {
			return inviteCount(t, e, result) == before+1
		})
		// Callbacks are asynchronous: give a stray one time to arrive before checking.
		time.Sleep(500 * time.Millisecond)
		assertNothingDelivered(t, e.agency, agency)
		assertNothingDelivered(t, e.voice, voice)
	}

	t.Run("unknown_number_404", func(t *testing.T) {
		refused(t, agencyTrunk, "+918000000201", 404, "unknown_number")
	})

	t.Run("did_on_another_trunk_403", func(t *testing.T) {
		// The number is voice's DID on voice's trunk; agency's trunk sends the INVITE.
		refused(t, agencyTrunk, "+918000000202", 403, "wrong_trunk")
	})

	t.Run("source_matches_no_trunk_403", func(t *testing.T) {
		// A replaced trunk's old address still passes the source filter while a call on
		// the old generation is live (its in-dialog requests must get through), but it
		// matches no trunk for a new INVITE.
		old := newTrunk(t, simtrunk.Options{IP: "127.0.0.43", DisableTCP: true})
		moved := newTrunk(t, simtrunk.Options{IP: "127.0.0.44", DisableTCP: true})
		e.putTrunk(e.agencyCtl, "movable", trunkSpec(old, "udp"))
		offer := e.agency.OfferURLFor("movable")
		if code := putDID(t, e.agencyCtl, "+918000000203", api.DidPutRequest{TrunkId: "movable", OfferUrl: &offer}); code != http.StatusCreated {
			t.Fatalf("PUT DID: %d", code)
		}
		e.agency.SetOfferPolicyFor("movable", e.agency.Stream(fakeconsumer.StreamOptions{Label: "movable"}))
		live, err := old.Dial(ctxT(t, 10*time.Second), simtrunk.DialOptions{Target: target, To: "+918000000203", From: "+919812300000"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := live.WaitState(ctxT(t, 10*time.Second), func(s simtrunk.CallState) bool { return s.Acked || s.FinalCode >= 300 }); err != nil {
			t.Fatal(err)
		}
		if st := live.State(); !st.Acked {
			t.Fatalf("live call not answered: %+v", st)
		}
		e.putTrunk(e.agencyCtl, "movable", trunkSpec(moved, "udp"))

		refused(t, old, "+918000000203", 403, "no_trunk")

		if err := live.Bye(ctxT(t, 5*time.Second), 16); err != nil {
			t.Fatal(err)
		}
		inboundStatus(t, e.agency, "+918000000203")
	})
}
