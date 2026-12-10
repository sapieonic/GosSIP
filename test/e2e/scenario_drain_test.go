//go:build scenario

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// TestScenarioDrainDuringCampaign: the operator drains the edge (deadline 4 s) while
// Agency runs a campaign and voice-core takes inbound calls. From the drain on, new dials
// are refused draining (with Retry-After, nothing sent) and inbound INVITEs get 503. Calls
// that end by themselves before the deadline end normally; the rest end at the deadline
// with system_shutdown (answered: BYE with cause 41; ringing: CANCEL). Every call gets
// exactly one hangup, and nothing is live afterwards.
func TestScenarioDrainDuringCampaign(t *testing.T) {
	sc := newScenario(t)
	const deadline = 4 * time.Second
	e := newEdge(t, edgeConfig{rtpPorts: scenarioPorts(), drainDeadline: 10 * time.Second})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.10", DisableTCP: true})
	e.putTrunk(e.agencyCtl, "sim", trunkSpec(tr, "udp"))
	e.putTrunk(e.voiceCtl, "carrier", trunkSpec(tr, "udp"))
	did := "+918000500001"
	url := e.voice.OfferURLFor("drain")
	sc.must(putDID(t, e.voiceCtl, did, api.DidPutRequest{TrunkId: "carrier", OfferUrl: &url}) == http.StatusCreated, "PUT DID")
	e.voice.SetOfferPolicyFor("drain", e.voice.Stream(fakeconsumer.StreamOptions{}))
	target := e.app.SIPAddr(sip.UDP).String()

	type placed struct {
		id, number string
		script     string
		at         time.Time
	}
	var (
		mu      sync.Mutex
		calls   []placed
		refused []string
		num     atomic.Int64
		wg      sync.WaitGroup
	)
	// Scripts cycle: short calls (end before the deadline), long calls (cut at the
	// deadline), and calls that never answer (cancelled at the deadline).
	scripts := []struct {
		name string
		s    simtrunk.Script
	}{
		{"short", answered(200*time.Millisecond, 1500*time.Millisecond)},
		{"long", answered(200*time.Millisecond, 0)},
		{"ringing", simtrunk.RingForever()},
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	dialling := make(chan struct{})
	var drainAt atomic.Pointer[time.Time]
	go func() {
		defer close(dialling)
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for ctx.Err() == nil {
			<-tick.C
			wg.Add(1)
			go func() {
				defer wg.Done()
				i := num.Add(1)
				n := fmt.Sprintf("+91997%07d", i)
				sp := scripts[int(i)%len(scripts)]
				tr.SetScript(n, sp.s)
				req := dialReq(e.agency, "sim", n, n)
				req.RingTimeoutS = ptr(30)
				at := time.Now()
				r := dial(t, e.agencyCtl, req, "")
				switch {
				case r.status == http.StatusCreated:
					mu.Lock()
					calls = append(calls, placed{r.call.Id, n, sp.name, at})
					mu.Unlock()
				case r.status == http.StatusServiceUnavailable && r.err != nil && r.err.Code == "draining":
					sc.check(r.err.RetryAfterS != nil && *r.err.RetryAfterS >= 1 && r.header.Get("Retry-After") != "",
						"draining refusal without Retry-After: %s", r.body)
					if d := drainAt.Load(); sc.check(d != nil && at.After(d.Add(-50*time.Millisecond)), "%s refused draining before the drain", n) {
						mu.Lock()
						refused = append(refused, n)
						mu.Unlock()
					}
				default:
					sc.check(false, "dial %s: %d %s", n, r.status, r.body)
				}
			}()
		}
	}()
	// Inbound callers before the drain stay up until the deadline.
	var inboundBefore []*simtrunk.Call
	for range 3 {
		c, err := tr.Dial(ctxT(t, 10*time.Second), simtrunk.DialOptions{Target: target, To: did})
		sc.must(err == nil, "inbound: %v", err)
		_, err = c.WaitState(ctxT(t, 10*time.Second), func(s simtrunk.CallState) bool { return s.Acked })
		sc.must(err == nil, "inbound not answered: %v", err)
		inboundBefore = append(inboundBefore, c)
	}
	time.Sleep(4 * time.Second)

	now := time.Now()
	drainAt.Store(&now)
	code, body, err := e.adminCtl.Do(context.Background(), http.MethodPost, "/v1/admin/drain",
		fmt.Appendf(nil, `{"deadline_s":%d}`, int(deadline/time.Second)), nil)
	sc.must(err == nil && code == http.StatusAccepted, "drain: %v %d %s", err, code, body)
	// Inbound during the drain: 503, no offer.
	in, err := tr.Dial(ctxT(t, 5*time.Second), simtrunk.DialOptions{Target: target, To: did})
	if sc.check(err == nil, "inbound during drain: %v", err) {
		st, _ := in.WaitState(ctxT(t, 5*time.Second), func(s simtrunk.CallState) bool { return s.FinalCode != 0 })
		sc.check(st.FinalCode == http.StatusServiceUnavailable, "inbound during drain answered %d", st.FinalCode)
	}
	time.Sleep(time.Second)
	stop()
	<-dialling
	wg.Wait()

	// Every call ends; the ones still up at the deadline with system_shutdown.
	dl := now.Add(deadline)
	counts := map[string]int{}
	for _, c := range calls {
		ev, err := e.agency.WaitHangup(ctxT(t, 20*time.Second), c.id)
		if !sc.check(err == nil, "%s (%s): no hangup: %v", c.number, c.script, err) {
			continue
		}
		key := c.script + ":" + ev.Status() + "/" + ev.Reason()
		counts[key]++
		switch c.script {
		case "short":
			// Short calls dialled late in the drain window may still be up at the deadline.
			if ev.Reason() == "system_shutdown" {
				sc.check(c.at.Add(1500*time.Millisecond).After(dl), "%s: short call cut although it should have ended first", c.number)
				sc.checkEnding(c.number, ev, outcome{status: "completed", reason: "system_shutdown", endedBy: "system", answered: true})
			} else {
				sc.checkEnding(c.number, ev, outcome{status: "completed", endedBy: "remote", answered: true, sip: -1})
			}
		case "long":
			sc.checkEnding(c.number, ev, outcome{status: "completed", reason: "system_shutdown", endedBy: "system", answered: true, sip: -1})
			sc.checkStop(c.number, e.agency, c.id, "system_shutdown")
			st, err := waitCall(t, tr, c.number).WaitEnded(ctxT(t, 5*time.Second))
			sc.check(err == nil && strings.Contains(st.EndReason, "cause=41"), "%s: trunk end %v %q", c.number, err, st.EndReason)
		case "ringing":
			sc.checkEnding(c.number, ev, outcome{status: "canceled", reason: "system_shutdown", endedBy: "system", answered: false})
			m, err := waitCall(t, tr, c.number).WaitMessage(ctxT(t, 5*time.Second), simtrunk.Received("CANCEL"))
			sc.check(err == nil && strings.Contains(m.Header("Reason"), "cause=41"), "%s: CANCEL %v %q", c.number, err, m.Header("Reason"))
		}
		if ev.Reason() == "system_shutdown" {
			lag := ev.ReceivedAt.Sub(dl)
			sc.observe("deadline → system_shutdown hangup", lag)
			sc.check(lag > -100*time.Millisecond && lag < 3*time.Second, "%s: ended %s after the deadline", c.number, lag)
		}
	}
	for _, c := range inboundBefore {
		st, err := c.WaitEnded(ctxT(t, 10*time.Second))
		sc.check(err == nil && st.EndedBy == "peer" && strings.Contains(st.EndReason, "cause=41"), "inbound call: %v %+v", err, st.EndReason)
	}
	for _, n := range refused {
		for _, c := range tr.Calls() {
			sc.check(c.State().To != n, "INVITE sent for %s refused draining", n)
		}
	}
	sc.note("%d calls placed, %d dials refused draining; endings %v", len(calls), len(refused), counts)
	sc.check(len(refused) > 5, "only %d dials refused draining", len(refused))
	sc.calls.Add(int64(len(calls) + len(inboundBefore)))

	res, err := e.agencyCtl.Health(context.Background())
	sc.check(err == nil && res.JSON200 != nil && res.JSON200.Draining, "health after the deadline: %v", err)
	sc.settled(e)
	aEnds := sc.exactlyOneEnding(e.agency)
	vEnds := sc.exactlyOneEnding(e.voice)
	sc.check(len(aEnds) == len(calls), "agency endings %d for %d calls", len(aEnds), len(calls))
	sc.check(len(vEnds) == len(inboundBefore), "voice-core endings %d", len(vEnds))
	for id, ev := range vEnds {
		sc.checkEnding("inbound "+id, ev, outcome{status: "completed", reason: "system_shutdown", endedBy: "system", answered: true, sip: -1})
	}
	m := e.metrics(t)
	sc.check(metricValue(m, "sip_drain_state") == 1, "sip_drain_state %v", metricValue(m, "sip_drain_state"))
	sc.check(int(metricSum(m, "sip_invites_total", `consumer="agency"`)) == len(calls), "agency invites %v, want %d",
		metricSum(m, "sip_invites_total", `consumer="agency"`), len(calls))
	sc.callbacksConsistent(e, e.agency, "ringing", "answer", "hangup")
	start := time.Now()
	e.stop()
	sc.check(time.Since(start) < 5*time.Second, "stop after the drain took %s", time.Since(start))
}
