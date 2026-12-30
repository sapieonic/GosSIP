//go:build smoke

package smoke

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// TestInboundLimitsOff: GOSSIP_INBOUND_CPS_PER_TRUNK and the two unconfirmed-call caps are
// documented as "0 disables" (ADR 0038). The edge starts with all three at 0 and refuses
// none of a burst three times the default rate.
func TestInboundLimitsOff(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.vars["GOSSIP_INBOUND_CPS_PER_TRUNK"] = "0"
	e.vars["GOSSIP_INBOUND_UNCONFIRMED_PER_TRUNK"] = "0"
	e.vars["GOSSIP_INBOUND_UNCONFIRMED_PER_CONSUMER"] = "0"
	startEdge(t, e)
	tr := newTrunk(t)
	putTrunk(t, e.agencyCtl(), "carrier", trunkSpec(tr, false))
	e.agency.SetOfferPolicy(fakeconsumer.Reject(603))
	const did = "+918000200177"
	if res, err := e.agencyCtl().PutDID(ctxT(t, 10*time.Second), did, api.DidPutRequest{TrunkId: "carrier"}); err != nil || res.StatusCode() != 201 {
		t.Fatalf("PUT DID: %v", err)
	}
	codes := map[int]int{}
	for range 30 {
		c, err := tr.Dial(context.Background(), simtrunk.DialOptions{Target: e.sipAddr, To: did, From: "+919812300077"})
		if err != nil {
			t.Fatal(err)
		}
		st, err := c.WaitEnded(ctxT(t, 10*time.Second))
		if err != nil {
			t.Fatalf("inbound call did not end: %v", err)
		}
		codes[st.FinalCode]++
	}
	if codes[603] != 30 {
		t.Errorf("final responses %v, want the consumer's 603 for all 30", codes)
	}
	if m := metrics(t, e); strings.Contains(m, `limit="inbound_trunk_cps"`) {
		t.Errorf("a rate refusal was counted:\n%s", grepLines(m, "sip_limit_refusals_total"))
	}
}
