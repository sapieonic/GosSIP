//go:build scenario

package e2e

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// TestScenarioAggregatorCampaignTCP: Agency dials 60 calls in bursts through a
// digest-authenticated aggregator trunk (simtrunk.ProfileAggregatorDigest: 407 on every
// INVITE, P-Asserted-Identity required, PCMA only) over TCP at 5 CPS. Every call must
// authenticate on its second INVITE (same Call-ID), the challenge round must not cost a
// second CPS token (first INVITEs respect the bucket), the edge must keep its TCP
// connections to the trunk few rather than one per call, and outcomes must map as usual.
func TestScenarioAggregatorCampaignTCP(t *testing.T) {
	sc := newScenario(t)
	const user, pass = "sim_agg_user", "sim-agg-pass"
	const cps = 5
	p := simtrunk.ProfileAggregatorDigest.WithCredentials(user, pass)
	opts := p.TrunkOptions("127.0.0.12")
	opts.Registrar = nil // outbound only here
	e := newEdge(t, edgeConfig{rtpPorts: scenarioPorts()})
	tr := newTrunk(t, opts)
	spec := trunkSpec(tr, "tcp")
	spec.Auth = api.TrunkAuthInput{Mode: "digest", Username: ptr(user), Password: ptr(pass)}
	spec.CallerIdHeader = "p_asserted_identity"
	spec.Cps = cps
	e.putTrunk(e.agencyCtl, "aggregator", spec)

	type planned struct {
		number string
		want   outcome
		id     string
	}
	var plan []*planned
	for i := range 60 {
		n := fmt.Sprintf("+91999%07d", i+1)
		var s simtrunk.Script
		var w outcome
		switch i % 4 {
		case 0, 1:
			s = p.FarEndBye(300*time.Millisecond, time.Duration(800+i*20)*time.Millisecond)
			w = outcome{status: "completed", endedBy: "remote", answered: true, sip: -1, stop: "remote_hangup"}
		case 2:
			s = p.Busy()
			w = outcome{status: "busy", endedBy: "remote", sip: 486, q850: -1}
		case 3:
			s = p.NoAnswer()
			w = outcome{status: "no_answer", endedBy: "remote", sip: 480, q850: -1}
		}
		tr.SetScript(n, s)
		plan = append(plan, &planned{number: n, want: w})
	}
	var wg sync.WaitGroup
	start := time.Now()
	refused := 0
	var mu sync.Mutex
	for i, c := range plan {
		if i > 0 && i%8 == 0 { // 8 a second against 5 CPS
			time.Sleep(time.Until(start.Add(time.Duration(i/8) * time.Second)))
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				t0 := time.Now()
				r := dial(t, e.agencyCtl, dialReq(e.agency, "aggregator", c.number, c.number), "")
				if r.err != nil && r.err.Code == "capacity_exceeded" && r.err.Details["limit"] == "trunk_cps" {
					mu.Lock()
					refused++
					mu.Unlock()
					time.Sleep(time.Second)
					continue
				}
				if sc.check(r.status == http.StatusCreated, "%s: dial %d %s", c.number, r.status, r.body) {
					c.id = r.call.Id
					sc.observe("dial→201 (digest, TCP, incl. CPS wait)", time.Since(t0))
				}
				return
			}
		}()
	}
	wg.Wait()
	for _, c := range plan {
		if c.id == "" {
			continue
		}
		ev, err := e.agency.WaitHangup(ctxT(t, 30*time.Second), c.id)
		if sc.check(err == nil, "%s: no hangup: %v", c.number, err) {
			sc.checkEnding(c.number, ev, c.want)
			if c.want.stop != "" {
				sc.checkStop(c.number, e.agency, c.id, c.want.stop)
			}
		}
		call := waitCall(t, tr, c.number)
		st := call.State()
		sc.check(st.Challenges == 1 && st.Authenticated && st.AuthUser == user, "%s: challenges %d authenticated %v",
			c.number, st.Challenges, st.Authenticated)
		invites := 0
		for _, m := range call.Messages() {
			if m.Dir == simtrunk.DirIn && m.Request() != nil && m.Method() == "INVITE" && !strings.Contains(m.Header("To"), "tag=") {
				invites++
			}
		}
		sc.check(invites == 2, "%s: %d initial INVITEs, want 2 (challenged, then with credentials)", c.number, invites)
	}
	times := initialInviteTimes(tr)
	worst, peak := cpsViolation(times, cps, cps, 1)
	sc.check(worst == "", "CPS exceeded: %s", worst)
	conns := map[string]bool{}
	for _, m := range tr.Messages() {
		if m.Dir == simtrunk.DirIn {
			conns[m.Remote] = true
		}
	}
	sc.check(len(conns) <= 4, "edge used %d TCP connections to the trunk for %d calls", len(conns), len(plan))
	sc.note("%d calls, %d dials refused trunk_cps and retried, peak %d INVITEs in 1 s, %d TCP connections",
		len(plan), refused, peak, len(conns))
	sc.calls.Add(int64(len(plan)))
	sc.settled(e)
	ends := sc.exactlyOneEnding(e.agency)
	sc.check(len(ends) == len(plan), "%d endings for %d calls", len(ends), len(plan))
	m := e.metrics(t)
	sc.check(int(metricSum(m, "sip_invites_total", `consumer="agency"`)) == len(plan), "sip_invites_total %v",
		metricSum(m, "sip_invites_total", `consumer="agency"`))
	sc.check(int(metricSum(m, "sip_final_responses_total", `code="407"`)) == 0, "407 challenges counted as final responses: %v",
		metricSum(m, "sip_final_responses_total", `code="407"`))
	sc.callbacksConsistent(e, e.agency, "ringing", "answer", "hangup")
}
