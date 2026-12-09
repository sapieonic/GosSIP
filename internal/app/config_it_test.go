package app

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// TestConfigLimitsApply sets each limit in the configuration and checks that the edge
// enforces it at exactly that value: the global ceiling with another consumer's
// reservation kept, a consumer's channel ceiling and CPS, its trunk and DID counts, and
// the number of ended calls kept per consumer.
func TestConfigLimitsApply(t *testing.T) {
	e := newITEdge(t, itConfig{cfg: func(c *config.Config) {
		c.GlobalChannels = 3
		a := c.Consumers[itAgency]
		a.ReservedChannels, a.MaxChannels, a.MaxTrunks, a.MaxDIDs = 0, 3, 2, 1
		c.Consumers[itAgency] = a
		v := c.Consumers[itVoice]
		v.ReservedChannels, v.MaxChannels, v.CPS = 1, 1, 0.2
		c.Consumers[itVoice] = v
		c.EndedCallsPerConsumer = 2
	}})
	ag, vc := e.agencyCtl, e.voiceCtl
	e.tr.SetDefaultScript(simtrunk.RingForever())

	// Trunks: two allowed, a third refused; replacing one at the limit is fine.
	e.putTrunk(ag, "t1", e.trunkSpec())
	e.putTrunk(ag, "t2", e.trunkSpec())
	if code, ec, b := raw(t, ag, "PUT", "/v1/trunks/t3", e.trunkSpec(), nil); code != 400 || ec != "invalid_request" ||
		parseItErr(b).Details["problem"] != "limit_reached" {
		t.Errorf("third trunk with MaxTrunks 2: %d %s %s", code, ec, b)
	}
	e.putTrunk(ag, "t1", e.trunkSpec())
	e.putTrunk(vc, "v1", e.trunkSpec())

	// DIDs: one allowed.
	offer := e.agency.OfferURL()
	if code, _, b := raw(t, ag, "PUT", "/v1/dids/+918000000001", map[string]any{"trunk_id": "t1", "offer_url": offer}, nil); code != 201 {
		t.Fatalf("first DID: %d %s", code, b)
	}
	if code, ec, b := raw(t, ag, "PUT", "/v1/dids/+918000000002", map[string]any{"trunk_id": "t1", "offer_url": offer}, nil); code != 400 ||
		ec != "invalid_request" || parseItErr(b).Details["problem"] != "limit_reached" {
		t.Errorf("second DID with MaxDIDs 1: %d %s %s", code, ec, b)
	}
	// Replacing the DID held at the limit is fine.
	if code, _, b := raw(t, ag, "PUT", "/v1/dids/+918000000001", map[string]any{"trunk_id": "t2", "offer_url": offer}, nil); code != 200 {
		t.Errorf("replacing a DID at the limit: %d %s", code, b)
	}

	// Channels: global 3 with one reserved for voice-core, so agency gets 2.
	var ids []string
	for i := range 2 {
		code, _, b := raw(t, ag, "POST", "/v1/calls", itDialReq(e.agency, "t1", fmt.Sprintf("+91980000010%d", i), "a"), nil)
		if code != 201 {
			t.Fatalf("agency call %d: %d %s", i, code, b)
		}
		ids = append(ids, callID(t, b))
	}
	code, ec, b := raw(t, ag, "POST", "/v1/calls", itDialReq(e.agency, "t1", "+919800000109", "a"), nil)
	if code != 503 || ec != "capacity_exceeded" || parseItErr(b).Details["limit"] != "global_channels" {
		t.Errorf("third agency call: %d %s", code, b)
	}
	// voice-core's reserved channel still works, its second call is over its own ceiling.
	code, _, b = raw(t, vc, "POST", "/v1/calls", itDialReq(e.voice, "v1", "+919800000200", "v"), nil)
	if code != 201 {
		t.Fatalf("voice-core reserved call: %d %s", code, b)
	}
	vcall := callID(t, b)
	code, ec, b = raw(t, vc, "POST", "/v1/calls", itDialReq(e.voice, "v1", "+919800000201", "v"), nil)
	if code != 429 || ec != "quota_exceeded" || parseItErr(b).Details["limit"] != "consumer_channels" {
		t.Errorf("voice-core second call: %d %s", code, b)
	}
	// Hang everything up, one call at a time (so they end in a known order); the
	// channels come back.
	for _, id := range append(ids, vcall) {
		ctl, fc := ag, e.agency
		if id == vcall {
			ctl, fc = vc, e.voice
		}
		if code, _, b := raw(t, ctl, "DELETE", "/v1/calls/"+id, nil, nil); code != 202 {
			t.Errorf("hangup %s: %d %s", id, code, b)
		}
		if _, err := fc.WaitHangup(itCtx(t, 10*time.Second), id); err != nil {
			t.Fatal(err)
		}
		itEventually(t, 5*time.Second, "call ended", func() bool {
			v, _ := e.app.Calls().Get(core.ConsumerID(fc.ID()), id)
			return v.Ended()
		})
	}
	// voice-core's CPS of 0.2 has no token for 5 s after its first call: refused, unsent.
	code, ec, b = raw(t, vc, "POST", "/v1/calls", itDialReq(e.voice, "v1", "+919800000202", "v"), nil)
	if code != 429 || ec != "quota_exceeded" || parseItErr(b).Details["limit"] != "consumer_cps" {
		t.Errorf("voice-core CPS: %d %s", code, b)
	}
	for _, c := range e.tr.Calls() {
		if c.State().To == "+919800000202" {
			t.Error("INVITE sent for a call refused by CPS")
		}
	}

	// Ended calls kept per consumer: 2, so the first of three is gone, the others remain.
	code, _, b = raw(t, ag, "POST", "/v1/calls", itDialReq(e.agency, "t1", "+919800000110", "a"), nil)
	if code != 201 {
		t.Fatalf("agency call: %d %s", code, b)
	}
	third := callID(t, b)
	raw(t, ag, "DELETE", "/v1/calls/"+third, nil, nil)
	if _, err := e.agency.WaitHangup(itCtx(t, 10*time.Second), third); err != nil {
		t.Fatal(err)
	}
	itEventually(t, 5*time.Second, "third call ended", func() bool {
		v, _ := e.app.Calls().Get(itAgency, third)
		return v.Ended()
	})
	if code, _, _ := raw(t, ag, "GET", "/v1/calls/"+ids[0], nil, nil); code != http.StatusNotFound {
		t.Errorf("oldest ended call still kept with EndedCallsPerConsumer 2: %d", code)
	}
	for _, id := range []string{ids[1], third} {
		if code, _, _ := raw(t, ag, "GET", "/v1/calls/"+id, nil, nil); code != http.StatusOK {
			t.Errorf("ended call %s: %d", id, code)
		}
	}
	// voice-core's ended call is not evicted by agency's volume.
	if code, _, _ := raw(t, vc, "GET", "/v1/calls/"+vcall, nil, nil); code != http.StatusOK {
		t.Errorf("voice-core ended call evicted by agency: %d", code)
	}
}
