//go:build scenario

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// tenantLoad counts what one consumer's workers did.
type tenantLoad struct {
	dials, refusals, inbound, inboundRefused atomic.Int64
	mu                                       sync.Mutex
	callIDs                                  []string
}

func (l *tenantLoad) add(id string) {
	l.mu.Lock()
	l.callIDs = append(l.callIDs, id)
	l.mu.Unlock()
}

// dialAtQuota dials until it gets a call, retrying quota refusals (the consumer is at its
// channel quota by design). It returns "" when ctx ends first.
func dialAtQuota(ctx context.Context, t *testing.T, sc *scenario, ctl *fakeconsumer.Control, req api.CallCreateRequest, l *tenantLoad) string {
	for ctx.Err() == nil {
		r := dial(t, ctl, req, "")
		if r.status == http.StatusCreated {
			l.dials.Add(1)
			l.add(r.call.Id)
			return r.call.Id
		}
		if sc.check(r.status == http.StatusTooManyRequests && r.err != nil && r.err.Code == "quota_exceeded" &&
			r.err.Details["limit"] == "consumer_channels", "dial %s: %d %s", req.To, r.status, r.body) {
			l.refusals.Add(1)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		return ""
	}
	return ""
}

// TestScenarioMixedTenants: Agency and voice-core run at their channel quotas at the same
// time on one trunk IP (each with its own trunk entry), voice-core also taking inbound calls
// on its DIDs from that IP. Agency's callback endpoint goes down for 30 s (connections
// dropped). Voice-core's callbacks must be unaffected (no retry, prompt delivery), every
// refusal must name the refused consumer's own quota, and after the outage every Agency
// callback must arrive, in order per call, under the contract retry policy.
func TestScenarioMixedTenants(t *testing.T) {
	sc := newScenario(t)
	const agencyMax, voiceMax = 12, 8
	const outage = 30 * time.Second
	e := newEdge(t, edgeConfig{rtpPorts: scenarioPorts(), agencyMax: agencyMax, voiceMax: voiceMax,
		globalChannels: agencyMax + voiceMax + 4, callbackRetry: &callbacks.RetryPolicy{}})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.3", DisableTCP: true})
	answer := func(bye time.Duration) simtrunk.Script {
		s := answered(150*time.Millisecond, bye)
		s.ByeQ850 = 16
		return s
	}
	tr.SetDefaultScript(answer(2500 * time.Millisecond))
	e.putTrunk(e.agencyCtl, "shared", trunkSpec(tr, "udp"))
	e.putTrunk(e.voiceCtl, "shared", trunkSpec(tr, "udp"))
	did := "+918000200001"
	url := e.voice.OfferURLFor("tenants")
	sc.must(putDID(t, e.voiceCtl, did, api.DidPutRequest{TrunkId: "shared", OfferUrl: &url}) == http.StatusCreated, "PUT DID")
	e.voice.SetOfferPolicyFor("tenants", e.voice.Stream(fakeconsumer.StreamOptions{}))
	target := e.app.SIPAddr(sip.UDP).String()

	var agency, voice tenantLoad
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var wg sync.WaitGroup
	var num atomic.Int64
	number := func() string { return fmt.Sprintf("+91992%07d", num.Add(1)) }

	// Agency: one worker per channel plus two extra, so it always presses on its quota.
	// The workers learn that a call ended from the stop frame: their callbacks may be down.
	for range agencyMax + 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				n := number()
				id := dialAtQuota(ctx, t, sc, e.agencyCtl, dialReq(e.agency, "shared", n, n), &agency)
				if id == "" {
					return
				}
				s, err := e.agency.WaitStream(ctxT(t, 20*time.Second), n)
				if sc.check(err == nil, "agency %s: no stream: %v", n, err) {
					_ = s.PlayAudio(ctxT(t, 5*time.Second), 200, 400, agentByte)
					_ = s.WaitDone(ctxT(t, 20*time.Second))
				}
			}
		}()
	}
	// Voice-core: 6 announcement workers, one more than its quota leaves beside...
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				n := number()
				id := dialAtQuota(ctx, t, sc, e.voiceCtl, dialReq(e.voice, "shared", n, n), &voice)
				if id == "" {
					return
				}
				if _, err := e.voice.WaitHangup(ctxT(t, 20*time.Second), id); err != nil {
					sc.check(false, "voice-core %s: no hangup: %v", id, err)
				}
			}
		}()
	}
	// ...and 3 callers ringing its DID from the shared trunk IP.
	for i := range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				c, err := tr.Dial(ctxT(t, 10*time.Second), simtrunk.DialOptions{Target: target, To: did,
					From: fmt.Sprintf("+9198000%05d", i)})
				if !sc.check(err == nil, "caller %d: %v", i, err) {
					return
				}
				st, err := c.WaitState(ctxT(t, 10*time.Second), func(s simtrunk.CallState) bool { return s.Acked || s.FinalCode >= 300 })
				if !sc.check(err == nil, "caller %d: %v", i, err) {
					return
				}
				if !st.Answered {
					// voice-core was at its quota: 503 with Retry-After, no callback. Call again.
					sc.check(st.FinalCode == http.StatusServiceUnavailable, "caller %d: final %d", i, st.FinalCode)
					voice.inboundRefused.Add(1)
					time.Sleep(300 * time.Millisecond)
					continue
				}
				voice.inbound.Add(1)
				time.Sleep(2 * time.Second)
				_ = c.Bye(ctxT(t, 5*time.Second), 16)
				offer, err := e.voice.WaitOffer(ctxT(t, 5*time.Second), func(ev fakeconsumer.Event) bool { return ev.String("sip_call_id") == c.ID })
				if sc.check(err == nil, "caller %d: no offer: %v", i, err) {
					voice.add(offer.CallID)
					_, err := e.voice.WaitEvent(ctxT(t, 10*time.Second), offer.CallID, "inbound-status")
					sc.check(err == nil, "caller %d: no inbound-status: %v", i, err)
				}
			}
		}()
	}

	time.Sleep(5 * time.Second)
	downAt := time.Now()
	e.agency.SetCallbackOutage(0)
	time.Sleep(outage)
	e.agency.EndCallbackOutage()
	upAt := time.Now()
	time.Sleep(5 * time.Second)
	stop()
	wg.Wait()
	sc.calls.Add(agency.dials.Load() + voice.dials.Load() + voice.inbound.Load())
	sc.note("agency: %d calls, %d quota refusals; voice-core: %d outbound, %d inbound, %d quota refusals, %d inbound refused (503)",
		agency.dials.Load(), agency.refusals.Load(), voice.dials.Load(), voice.inbound.Load(), voice.refusals.Load(), voice.inboundRefused.Load())
	sc.check(agency.refusals.Load() > 0, "agency never reached its quota")

	// Every Agency callback arrives after the outage, in order (fakeconsumer checks sequence
	// and in-flight order), each call with ringing, answer, hangup.
	for _, id := range agency.callIDs {
		evs, err := e.agency.WaitEvents(ctxT(t, 90*time.Second), id, 3)
		if !sc.check(err == nil, "agency call %s: events %v: %v", id, e.agency.EventNames(id), err) {
			continue
		}
		sc.check(fmt.Sprint(names(evs)) == "[ringing answer hangup]", "agency call %s: events %v", id, names(evs))
	}
	var last time.Time
	inOutage := 0
	for _, ev := range e.agency.Events("") {
		if ev.ReceivedAt.After(downAt.Add(500*time.Millisecond)) && ev.ReceivedAt.Before(upAt) {
			inOutage++
		}
		if ev.ReceivedAt.After(last) {
			last = ev.ReceivedAt
		}
	}
	sc.check(inOutage == 0, "%d agency callbacks accepted during the outage", inOutage)
	sc.note("agency backlog delivered %s after the endpoint came back", last.Sub(upAt).Round(100*time.Millisecond))
	failed := 0
	for _, d := range e.agency.Deliveries("") {
		if d.Injected {
			failed++
		}
	}
	sc.note("agency: %d delivery attempts failed during the outage", failed)
	sc.check(failed > 0, "no agency delivery attempt failed during the outage")

	// Voice-core: never retried, delivered promptly throughout.
	for _, ev := range e.voice.Events("") {
		if at, err := time.Parse(time.RFC3339Nano, ev.String("occurred_at")); err == nil {
			sc.observe("voice-core callback delay", ev.ReceivedAt.Sub(at))
			if !ev.Offer {
				sc.check(ev.ReceivedAt.Sub(at) < time.Second, "voice-core %s %s delivered %s late", ev.CallID, ev.Event, ev.ReceivedAt.Sub(at))
			}
		}
		sc.check(ev.Deliveries == 1, "voice-core %s %s delivered %d times", ev.CallID, ev.Event, ev.Deliveries)
	}
	for _, id := range voice.callIDs {
		_, err := e.voice.WaitEvent(ctxT(t, 10*time.Second), id, map[bool]string{true: "inbound-status", false: "hangup"}[isInbound(e.voice, id)])
		sc.check(err == nil, "voice-core call %s: no ending: %v", id, err)
	}

	sc.settled(e)
	aEnds := sc.exactlyOneEnding(e.agency)
	vEnds := sc.exactlyOneEnding(e.voice)
	sc.check(len(aEnds) == len(agency.callIDs), "agency: %d endings for %d calls", len(aEnds), len(agency.callIDs))
	sc.check(len(vEnds) == len(voice.callIDs), "voice-core: %d endings for %d calls", len(vEnds), len(voice.callIDs))
	for id, ev := range aEnds {
		sc.checkEnding("agency "+id, ev, outcome{status: "completed", endedBy: "remote", answered: true, sip: -1, q850: 16})
	}
	for id, ev := range vEnds {
		sc.checkEnding("voice-core "+id, ev, outcome{status: "completed", endedBy: "remote", answered: true, sip: -1, q850: 16})
	}
	m := e.metrics(t)
	sc.callbacksConsistent(e, e.agency, "ringing", "answer", "hangup")
	sc.callbacksConsistent(e, e.voice, "ringing", "answer", "hangup", "inbound-status")
	sc.check(metricSum(m, "sip_callbacks_retried_total", `consumer="agency"`) > 0, "agency retries not counted")
	sc.check(metricSum(m, "sip_callbacks_retried_total", `consumer="voice-core"`) == 0, "voice-core retried %v",
		metricSum(m, "sip_callbacks_retried_total", `consumer="voice-core"`))
	sc.check(metricSum(m, "sip_callbacks_dropped_total") == 0, "callbacks dropped: %v", metricSum(m, "sip_callbacks_dropped_total"))
	for cons, l := range map[string]*tenantLoad{"agency": &agency, "voice-core": &voice} {
		got := metricSum(m, "sip_limit_refusals_total", `consumer="`+cons+`"`)
		sc.check(int64(got) == l.refusals.Load()+l.inboundRefused.Load(), "sip_limit_refusals_total{%s} = %v, saw %d+%d", cons, got,
			l.refusals.Load(), l.inboundRefused.Load())
		sc.check(metricSum(m, "sip_limit_refusals_total", `consumer="`+cons+`"`, `limit="consumer_channels"`) == got,
			"%s refused for another limit than its own channels", cons)
	}
	sc.check(int64(metricSum(m, "sip_invites_total", `consumer="agency"`)) == agency.dials.Load(), "agency invites %v",
		metricSum(m, "sip_invites_total", `consumer="agency"`))
	sc.check(int64(metricSum(m, "sip_invites_total", `consumer="voice-core"`, `direction="outbound"`)) == voice.dials.Load(),
		"voice-core outbound invites %v", metricSum(m, "sip_invites_total", `consumer="voice-core"`, `direction="outbound"`))
	inbound := metricSum(m, "sip_invites_total", `consumer="voice-core"`, `direction="inbound"`)
	sc.check(int64(inbound) == voice.inbound.Load()+voice.inboundRefused.Load(), "voice-core inbound invites %v, want %d answered + %d refused",
		inbound, voice.inbound.Load(), voice.inboundRefused.Load())
	sc.note("voice-core inbound invites by result: answered %v, refused %v", metricSum(m, "sip_invites_total", `consumer="voice-core"`, `direction="inbound"`, `result="answered"`),
		inbound-metricSum(m, "sip_invites_total", `consumer="voice-core"`, `direction="inbound"`, `result="answered"`))
}

func isInbound(fc *fakeconsumer.Consumer, callID string) bool {
	for _, ev := range fc.Events(callID) {
		if ev.Direction == "inbound" {
			return true
		}
	}
	return false
}
