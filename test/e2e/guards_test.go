package e2e

import (
	"net/http"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/netguard"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// TestSignatureMismatch: when the edge signs with a secret the consumer does not hold, the
// consumer refuses the media WebSocket upgrade and every callback (401). The call ends
// stream_unavailable, the trunk gets a BYE, and nothing reaches the consumer.
func TestSignatureMismatch(t *testing.T) {
	t.Parallel()
	agency := fakeconsumer.New(t, fakeconsumer.Options{
		ConsumerID: agencyID,
		Token:      "gtk_e2e_" + agencyID + "_token_0123456789abcdefghijklmnop",
		Secrets:    []string{"gsk_e2e_" + agencyID + "_secret_0123456789abcdefghijklmnop"},
		NoAutoFail: true,
	})
	e := newEdge(t, edgeConfig{agency: agency, agencySecret: "gsk_e2e_someone_else_secret_0123456789abcdefghij"})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
	e.putTrunk(e.agencyCtl, "sim", trunkSpec(tr, "udp"))
	n := "+919841000001"
	tr.SetScript(n, answered(50*time.Millisecond, 0))
	c := mustDial(t, e.agencyCtl, dialReq(agency, "sim", n, n))

	var v *api.Call
	eventually(t, 15*time.Second, "the call to end", func() bool {
		_, v = getCall(t, e.agencyCtl, c.Id)
		return v != nil && v.State == "ended"
	})
	if string(deref(v.Status)) != "completed" || string(deref(v.Reason)) != "stream_unavailable" || !v.Answered {
		t.Errorf("call %+v status %s reason %s", v, deref(v.Status), deref(v.Reason))
	}
	if _, err := waitCall(t, tr, n).WaitMessage(ctxT(t, 5*time.Second), simtrunk.Received(siplib.BYE)); err != nil {
		t.Errorf("no BYE: %v", err)
	}
	if len(agency.Streams()) != 0 {
		t.Error("a stream was accepted")
	}
	if ev := agency.EventNames(c.Id); len(ev) != 0 {
		t.Errorf("callbacks accepted: %v", ev)
	}
	kinds := map[string]int{}
	for _, r := range agency.TakeRejections() {
		kinds[r.Endpoint]++
	}
	if kinds["stream"] == 0 || kinds["callback"] == 0 {
		t.Errorf("rejections %v, want stream and callback", kinds)
	}
}

// TestEgressRefusesLoopbackConsumer: with the production egress policy, a consumer whose
// stream and callback URLs resolve to loopback is never connected to (SSRF guard: the
// address is checked after DNS resolution, so rebinding a consumer host does not help). The
// call ends stream_unavailable and the consumer sees nothing at all.
func TestEgressRefusesLoopbackConsumer(t *testing.T) {
	t.Parallel()
	agency := newConsumer(t, agencyID)
	// Callbacks are retried until the edge stops; do not wait long for them then.
	e := newEdge(t, edgeConfig{agency: agency, productionEgress: true, callbackFlush: 200 * time.Millisecond})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
	e.putTrunk(e.agencyCtl, "sim", trunkSpec(tr, "udp"))
	n := "+919841000002"
	tr.SetScript(n, answered(50*time.Millisecond, 0))
	c := mustDial(t, e.agencyCtl, dialReq(agency, "sim", n, n))

	var v *api.Call
	eventually(t, 15*time.Second, "the call to end", func() bool {
		_, v = getCall(t, e.agencyCtl, c.Id)
		return v != nil && v.State == "ended"
	})
	if string(deref(v.Reason)) != "stream_unavailable" {
		t.Errorf("call %+v status %s reason %s", v, deref(v.Status), deref(v.Reason))
	}
	if len(agency.Streams()) != 0 {
		t.Error("a stream reached the consumer")
	}
	if ev := agency.EventNames(c.Id); len(ev) != 0 {
		t.Errorf("callbacks reached the consumer: %v", ev)
	}
	if r := agency.TakeRejections(); len(r) != 0 {
		t.Errorf("the consumer was contacted: %v", r)
	}
}

// TestInboundTCP: an inbound call over TCP from a known trunk is streamed; a TCP INVITE
// from an unknown source gets no answer at all and is counted.
func TestInboundTCP(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.12"})
	spec := trunkSpec(tr, "tcp")
	e.putTrunk(e.agencyCtl, "carrier", spec)
	target := e.app.SIPAddr(sip.TCP).String()

	t.Run("routed", func(t *testing.T) {
		url := e.agency.OfferURLFor("tcp")
		if code := putDID(t, e.agencyCtl, "+918000000101", api.DidPutRequest{TrunkId: "carrier", OfferUrl: &url}); code != http.StatusCreated {
			t.Fatalf("PUT DID %d", code)
		}
		e.agency.SetOfferPolicyFor("tcp", e.agency.Stream(fakeconsumer.StreamOptions{Label: "in-tcp"}))
		c, err := tr.Dial(ctxT(t, 10*time.Second), simtrunk.DialOptions{Target: target, Transport: "TCP", To: "+918000000101", From: "+919812300001"})
		if err != nil {
			t.Fatal(err)
		}
		if st, err := c.WaitState(ctxT(t, 10*time.Second), func(s simtrunk.CallState) bool { return s.Acked || s.FinalCode >= 300 }); err != nil || st.FinalCode != 200 {
			t.Fatalf("state %+v %v", st, err)
		}
		s, err := e.agency.WaitStream(ctxT(t, 10*time.Second), "in-tcp")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("media")); err != nil {
			t.Fatalf("no caller audio: %v", err)
		}
		if err := c.Bye(ctxT(t, 5*time.Second), 16); err != nil {
			t.Fatal(err)
		}
		ev := inboundStatus(t, e.agency, "+918000000101")
		if ev.Status() != "completed" || ev.String("ended_by") != "remote" {
			t.Errorf("inbound-status %s", ev.Body)
		}
		if st := c.State(); st.Transport != "TCP" {
			t.Errorf("transport %s", st.Transport)
		}
	})

	t.Run("unknown_source", func(t *testing.T) {
		stranger := newTrunk(t, simtrunk.Options{IP: "127.0.0.13", DisableUDP: true})
		drops := func() float64 {
			return max(0, metricValue(e.metrics(t), "sip_unknown_source_drops_total", `transport="tcp"`, `reason="unknown_source"`))
		}
		before := drops()
		_, _ = stranger.Dial(ctxT(t, 3*time.Second), simtrunk.DialOptions{Target: target, Transport: "TCP", To: "+918000000101"})
		time.Sleep(1500 * time.Millisecond)
		for _, m := range stranger.Messages() {
			if m.Dir == simtrunk.DirIn {
				t.Fatalf("the edge answered an unknown TCP source: %s", m)
			}
		}
		if after := drops(); after <= before {
			t.Errorf("tcp unknown-source drops %v → %v", before, after)
		}
	})
}

// TestSourceFlood: a known trunk IP that floods new INVITEs is rate limited (most get no
// answer, counted as rate_limited) but is never banned: once the bucket refills it is
// answered again.
func TestSourceFlood(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{sourceLimits: netguard.Limits{Rate: 2, Burst: 4}})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.14", DisableTCP: true})
	e.putTrunk(e.agencyCtl, "carrier", trunkSpec(tr, "udp"))
	target := e.app.SIPAddr(sip.UDP).String()
	limited := func() float64 {
		return max(0, metricValue(e.metrics(t), "sip_unknown_source_drops_total", `reason="rate_limited"`))
	}
	before := limited()

	const flood = 25
	calls := make([]*simtrunk.Call, 0, flood)
	for i := range flood {
		// No DID: an answered INVITE gets 404.
		c, err := tr.Dial(ctxT(t, 5*time.Second), simtrunk.DialOptions{Target: target, To: "+91800000020" + string(rune('0'+i%10))})
		if err != nil {
			t.Fatal(err)
		}
		calls = append(calls, c)
	}
	time.Sleep(400 * time.Millisecond)
	answered := 0
	for _, c := range calls {
		if st := c.State(); st.FinalCode != 0 || len(st.Provisionals) > 0 {
			answered++
		}
	}
	if answered == 0 || answered > 8 {
		t.Errorf("%d of %d flooded INVITEs answered, want 1..8 (burst 4, 2/s)", answered, flood)
	}
	if after := limited(); after < before+flood-8 {
		t.Errorf("rate_limited drops %v → %v", before, after)
	}

	// Not banned: after the bucket refills a new INVITE is answered.
	time.Sleep(2500 * time.Millisecond)
	c, err := tr.Dial(ctxT(t, 5*time.Second), simtrunk.DialOptions{Target: target, To: "+918000000299"})
	if err != nil {
		t.Fatal(err)
	}
	if st, err := c.WaitState(ctxT(t, 5*time.Second), func(s simtrunk.CallState) bool { return s.FinalCode != 0 }); err != nil || st.FinalCode != 404 {
		t.Errorf("after the flood: %+v %v", st.FinalCode, err)
	}
}
