//go:build smoke

package smoke

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// TestDIDPrefixesStopSquatting: DID tables are empty after every start (ADR 0003), so
// without an operator statement of who owns which numbers the first PUT wins and a
// consumer that re-pushes first after a restart takes the other's numbers and their calls
// (audit VOIP-4). With GOSSIP_CONSUMER_<ID>_DID_PREFIXES set (ADR 0039), a PUT outside the
// consumer's prefixes is refused with 403 and the owner's own PUT still succeeds.
func TestDIDPrefixesStopSquatting(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.vars[consumerVarPrefix(agencyID)+"DID_PREFIXES"] = "+91800010"
	e.vars[consumerVarPrefix(voiceID)+"DID_PREFIXES"] = "+91800020,+91800021"
	startEdge(t, e)
	tr := newTrunk(t)
	putTrunk(t, e.agencyCtl(), "carrier", trunkSpec(tr, false))
	putTrunk(t, e.voiceCtl(), "carrier", trunkSpec(tr, false))
	put := func(who string, number string) (int, map[string]any) {
		t.Helper()
		ctl := e.agencyCtl()
		if who == voiceID {
			ctl = e.voiceCtl()
		}
		code, body, err := ctl.Do(ctxT(t, 10*time.Second), http.MethodPut, "/v1/dids/"+number, []byte(`{"trunk_id":"carrier"}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			Error struct {
				Code    string         `json:"code"`
				Details map[string]any `json:"details"`
			} `json:"error"`
		}
		_ = json.Unmarshal(body, &out)
		if out.Error.Details == nil {
			out.Error.Details = map[string]any{}
		}
		out.Error.Details["code"] = out.Error.Code
		return code, out.Error.Details
	}
	// agency re-pushes first, as after a restart, and tries voice-core's number.
	if code, d := put(agencyID, "+918000200123"); code != http.StatusForbidden ||
		d["code"] != "destination_not_allowed" || d["reason"] != "did_outside_consumer_prefixes" || d["number"] != "+918000200123" {
		t.Fatalf("agency PUT of voice-core's number: %d %v, want 403 did_outside_consumer_prefixes", code, d)
	}
	if code, d := put(voiceID, "+918000200123"); code != http.StatusCreated {
		t.Fatalf("voice-core PUT of its own number: %d %v", code, d)
	}
	if code, d := put(agencyID, "+918000100001"); code != http.StatusCreated {
		t.Fatalf("agency PUT of its own number: %d %v", code, d)
	}
}
