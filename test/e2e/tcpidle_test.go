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

// TestTCPCallsOutliveIdleTimeout (readiness review S1): TCP calls on a trunk with OPTIONS
// disabled, so no SIP crosses the connection after the call is set up, last longer than
// GOSSIP_SIP_TCP_IDLE_TIMEOUT and end normally. The edge used to close its idle trunk
// connection and end the outbound call with transport_error.
func TestTCPCallsOutliveIdleTimeout(t *testing.T) {
	t.Parallel()
	const idle = 1500 * time.Millisecond
	e := newEdge(t, edgeConfig{noRTP: 20 * time.Second, tcpIdle: idle})

	t.Run("outbound", func(t *testing.T) {
		tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1"})
		e.putTrunk(e.agencyCtl, "sim-tcp-idle", trunkSpec(tr, "tcp"))
		n := "+918000999001"
		tr.SetScript(n, answered(100*time.Millisecond, 4*idle))
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim-tcp-idle", n, n))
		hangup(t, e.agency, c.Id, "completed", "", "remote")
	})

	t.Run("inbound", func(t *testing.T) {
		tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.14", DisableUDP: true})
		e.putTrunk(e.agencyCtl, "carrier-tcp-idle", trunkSpec(tr, "tcp"))
		did := "+918000000141"
		url := e.agency.OfferURLFor("tcp-idle")
		if code := putDID(t, e.agencyCtl, did, api.DidPutRequest{TrunkId: "carrier-tcp-idle", OfferUrl: &url}); code != http.StatusCreated {
			t.Fatalf("PUT DID %d", code)
		}
		e.agency.SetOfferPolicyFor("tcp-idle", e.agency.Stream(fakeconsumer.StreamOptions{Label: "in-tcp-idle"}))
		c, err := tr.Dial(ctxT(t, 10*time.Second), simtrunk.DialOptions{
			Target: e.app.SIPAddr(sip.TCP).String(), Transport: "TCP", To: did, From: "+919812300041",
		})
		if err != nil {
			t.Fatal(err)
		}
		if st, err := c.WaitState(ctxT(t, 10*time.Second), func(s simtrunk.CallState) bool { return s.Acked || s.FinalCode >= 300 }); err != nil || st.FinalCode != 200 {
			t.Fatalf("state %+v %v", st, err)
		}
		time.Sleep(4 * idle) // no SIP in either direction
		if st := c.State(); st.Ended {
			t.Fatalf("inbound call ended during the idle period: %+v", st)
		}
		if err := c.Bye(ctxT(t, 5*time.Second), 16); err != nil {
			t.Fatal(err)
		}
		ev := inboundStatus(t, e.agency, did)
		if ev.Status() != "completed" || ev.String("ended_by") != "remote" {
			t.Errorf("inbound-status %s", ev.Body)
		}
	})
}
