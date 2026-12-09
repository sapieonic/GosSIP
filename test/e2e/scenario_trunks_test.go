//go:build scenario

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// trunkStates polls a trunk's state through the consumer's health view and records each
// change, until ctx ends.
func trunkStates(ctx context.Context, ctl *fakeconsumer.Control, id string) func() []string {
	var mu sync.Mutex
	var seen []string
	go func() {
		for ctx.Err() == nil {
			if res, err := ctl.GetTrunk(ctx, id); err == nil && res.JSON200 != nil {
				st := string(res.JSON200.State) + "/" + string(res.JSON200.Registration.State)
				mu.Lock()
				if len(seen) == 0 || seen[len(seen)-1] != st {
					seen = append(seen, st)
				}
				mu.Unlock()
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(seen)
	}
}

func trunkState(ctl *fakeconsumer.Control, id string) string {
	res, err := ctl.GetTrunk(context.Background(), id)
	if err != nil || res.JSON200 == nil {
		return ""
	}
	return string(res.JSON200.State)
}

// TestScenarioTrunkFlap: during a campaign, the preferred trunk stops answering OPTIONS.
// After three failed probes it goes down: Agency's dials to it are refused trunk_down
// unsent and Agency fails over to the second trunk, while the calls already up on the
// flapping trunk carry on to a normal end. When OPTIONS come back the trunk goes up and
// Agency moves back.
func TestScenarioTrunkFlap(t *testing.T) {
	sc := newScenario(t)
	e := newEdge(t, edgeConfig{rtpPorts: scenarioPorts(),
		probeJitter: func(time.Duration, bool) time.Duration { return 200 * time.Millisecond }})
	trA := newTrunk(t, simtrunk.Options{IP: "127.0.0.2", DisableTCP: true})
	trB := newTrunk(t, simtrunk.Options{IP: "127.0.0.3", DisableTCP: true})
	for id, tr := range map[string]*simtrunk.Trunk{"primary": trA, "backup": trB} {
		tr.SetDefaultScript(answered(200*time.Millisecond, 2500*time.Millisecond))
		spec := trunkSpec(tr, "udp")
		spec.Options = &api.TrunkOptions{Enabled: ptr(true), IntervalS: ptr(10)}
		e.putTrunk(e.agencyCtl, id, spec)
	}
	eventually(t, 5*time.Second, "both trunks up", func() bool {
		return trunkState(e.agencyCtl, "primary") == "up" && trunkState(e.agencyCtl, "backup") == "up"
	})
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	states := trunkStates(ctx, e.agencyCtl, "primary")

	type placed struct{ id, number, trunk string }
	var (
		mu       sync.Mutex
		calls    []placed
		refused  []string // numbers refused trunk_down
		num      atomic.Int64
		wg       sync.WaitGroup
		dialling = make(chan struct{})
	)
	// The dialler: 6 dials a second, primary first, backup when primary is down.
	go func() {
		defer close(dialling)
		tick := time.NewTicker(160 * time.Millisecond)
		defer tick.Stop()
		for ctx.Err() == nil {
			<-tick.C
			wg.Add(1)
			go func() {
				defer wg.Done()
				n := fmt.Sprintf("+91993%07d", num.Add(1))
				r := dial(t, e.agencyCtl, dialReq(e.agency, "primary", n, n), "")
				trunk := "primary"
				if r.status == http.StatusServiceUnavailable && r.err != nil && r.err.Code == "trunk_down" {
					sc.check(r.err.RetryAfterS != nil && r.header.Get("Retry-After") != "", "trunk_down without Retry-After: %s", r.body)
					mu.Lock()
					refused = append(refused, n)
					mu.Unlock()
					trunk = "backup"
					r = dial(t, e.agencyCtl, dialReq(e.agency, "backup", n, n), "")
				}
				if !sc.check(r.status == http.StatusCreated, "dial %s on %s: %d %s", n, trunk, r.status, r.body) {
					return
				}
				mu.Lock()
				calls = append(calls, placed{r.call.Id, n, trunk})
				mu.Unlock()
			}()
		}
	}()

	time.Sleep(2 * time.Second)
	flapAt := time.Now()
	trA.SetOptionsCode(simtrunk.OptionsNoAnswer)
	eventually(t, 10*time.Second, "primary down", func() bool { return trunkState(e.agencyCtl, "primary") == "down" })
	downAt := time.Now()
	sc.observe("OPTIONS stop → trunk down", downAt.Sub(flapAt))
	sc.check(metricValue(e.metrics(t), "sip_trunk_up", `trunk="primary"`) == 0, "sip_trunk_up{primary} not 0 while down")
	// Live calls on the primary when it went down.
	mu.Lock()
	var liveOnPrimary []placed
	for _, c := range calls {
		if c.trunk == "primary" {
			if _, v := getCall(t, e.agencyCtl, c.id); v != nil && v.State != "ended" {
				liveOnPrimary = append(liveOnPrimary, c)
			}
		}
	}
	mu.Unlock()
	time.Sleep(3 * time.Second)
	trA.SetOptionsCode(200)
	eventually(t, 10*time.Second, "primary up", func() bool { return trunkState(e.agencyCtl, "primary") == "up" })
	sc.observe("OPTIONS back → trunk up", time.Since(downAt.Add(3*time.Second)))
	time.Sleep(2 * time.Second)
	stop()
	<-dialling
	wg.Wait()

	sc.check(slices.Equal(states(), []string{"up/disabled", "down/disabled", "up/disabled"}), "primary states %v", states())
	optionsWhileDown := 0
	for _, m := range trA.Messages() {
		if m.Dir == simtrunk.DirIn && m.Method() == siplib.OPTIONS && m.Time.After(flapAt) && m.Time.Before(downAt) {
			optionsWhileDown++
		}
	}
	sc.check(optionsWhileDown >= 3, "%d unanswered OPTIONS before down, want 3", optionsWhileDown)
	sc.check(len(refused) > 0, "no dial refused trunk_down")
	sc.check(len(liveOnPrimary) > 0, "no call was live on the primary when it went down")
	sc.note("%d calls, %d refused trunk_down and failed over, %d live on the primary through the flap",
		len(calls), len(refused), len(liveOnPrimary))
	for _, n := range refused {
		for _, c := range trA.Calls() {
			sc.check(c.State().To != n, "INVITE for %s reached the down primary", n)
		}
	}
	// Agency moved back to the primary.
	lastPrimary := false
	for _, c := range calls[max(0, len(calls)-5):] {
		lastPrimary = lastPrimary || c.trunk == "primary"
	}
	sc.check(lastPrimary, "Agency never moved back to the primary")
	for _, c := range calls {
		ev := hangup(t, e.agency, c.id, "completed", "", "remote")
		_ = ev
	}
	for _, c := range liveOnPrimary {
		st, err := waitCall(t, trA, c.number).WaitEnded(ctxT(t, 10*time.Second))
		sc.check(err == nil && st.EndedBy == "trunk", "live call %s on the flapping trunk: %v %+v", c.number, err, st.EndedBy)
	}
	sc.calls.Add(int64(len(calls)))
	sc.settled(e)
	ends := sc.exactlyOneEnding(e.agency)
	sc.check(len(ends) == len(calls), "%d endings for %d calls", len(ends), len(calls))
	m := e.metrics(t)
	sc.check(int(metricSum(m, "sip_invites_total", `consumer="agency"`)) == len(calls), "sip_invites_total %v, want %d",
		metricSum(m, "sip_invites_total", `consumer="agency"`), len(calls))
	sc.callbacksConsistent(e, e.agency, "ringing", "answer", "hangup")
}

// TestScenarioRegisterRecovery: a REGISTER-mode trunk registers and refreshes a short
// binding; inbound calls it delivers are streamed. Then its registrar refuses every
// REGISTER: failures are counted and, once the binding has expired, health shows failed.
// When the registrar accepts again the edge registers on its next back-off attempt and
// calls flow again.
func TestScenarioRegisterRecovery(t *testing.T) {
	sc := newScenario(t)
	e := newEdge(t, edgeConfig{rtpPorts: scenarioPorts()})
	// Grants of 8 s: refreshed every 5 s (register.MinRefresh). A grant at or below 5 s
	// would expire before each refresh and the registration would flap (see the report).
	good := simtrunk.Registrar{Realm: "carrier.example", Users: map[string]string{"vc_reg": "reg-secret"}, MaxExpires: 8}
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.7", DisableTCP: true, Registrar: &good})
	spec := trunkSpec(tr, "udp")
	spec.Auth = api.TrunkAuthInput{Mode: "digest", Username: ptr("vc_reg"), Password: ptr("reg-secret")}
	spec.Register = &api.TrunkRegister{Enabled: true, ExpiresS: ptr(60), ContactUser: ptr("918045670001")}
	e.putTrunk(e.voiceCtl, "reg", spec)
	did := "+918000300001"
	url := e.voice.OfferURLFor("reg")
	sc.must(putDID(t, e.voiceCtl, did, api.DidPutRequest{TrunkId: "reg", OfferUrl: &url}) == http.StatusCreated, "PUT DID")
	e.voice.SetOfferPolicyFor("reg", e.voice.Stream(fakeconsumer.StreamOptions{}))
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	states := trunkStates(ctx, e.voiceCtl, "reg")
	target := e.app.SIPAddr(sip.UDP).String()

	okRegs := func() int {
		n := 0
		for _, r := range tr.Registrations() {
			if r.Status == 200 && r.Granted > 0 {
				n++
			}
		}
		return n
	}
	regState := func() string {
		res, err := e.voiceCtl.GetTrunk(context.Background(), "reg")
		if err != nil || res.JSON200 == nil {
			return ""
		}
		return string(res.JSON200.Registration.State)
	}
	inbound := func(label string) {
		c, err := tr.Dial(ctxT(t, 10*time.Second), simtrunk.DialOptions{Target: target, To: did})
		if !sc.check(err == nil, "%s: dial: %v", label, err) {
			return
		}
		st, err := c.WaitState(ctxT(t, 10*time.Second), func(s simtrunk.CallState) bool { return s.Acked || s.FinalCode >= 300 })
		if !sc.check(err == nil && st.Answered, "%s: not answered: %v %d", label, err, st.FinalCode) {
			return
		}
		time.Sleep(500 * time.Millisecond)
		_ = c.Bye(ctxT(t, 5*time.Second), 16)
		ev := inboundStatus(t, e.voice, did)
		_ = ev
		sc.calls.Add(1)
	}

	eventually(t, 15*time.Second, "registered with refreshes", func() bool { return okRegs() >= 3 && regState() == "registered" })
	inbound("registered")

	refuseAt := time.Now()
	bad := good
	bad.RejectCode = 503
	tr.SetRegistrar(bad)
	eventually(t, 20*time.Second, "registration failed", func() bool { return regState() == "failed" })
	sc.observe("registrar refuses → failed", time.Since(refuseAt))
	m := e.metrics(t)
	sc.check(metricSum(m, "sip_register_failures_total", `trunk="reg"`) >= 1, "sip_register_failures_total = %v",
		metricSum(m, "sip_register_failures_total", `trunk="reg"`))
	// Inbound calls from the trunk's address still route while unregistered.
	inbound("unregistered")

	recoverAt := time.Now()
	tr.SetRegistrar(good)
	eventually(t, 45*time.Second, "registered again", func() bool { return regState() == "registered" })
	sc.observe("registrar back → registered", time.Since(recoverAt))
	before := okRegs()
	eventually(t, 10*time.Second, "refreshing again", func() bool { return okRegs() >= before+1 })
	inbound("re-registered")
	stop()

	got := states()
	var regs []string
	for _, st := range got {
		if st != "unknown/registering" {
			regs = append(regs, st)
		}
	}
	sc.check(slices.Equal(regs, []string{"unknown/registered", "unknown/failed", "unknown/registered"}),
		"registration states %v, want registered, failed, registered (no flapping)", got)
	sc.note("trunk states seen: %v", got)
	failures := 0
	for _, r := range tr.Registrations() {
		if r.Status == 503 {
			failures++
		}
	}
	sc.note("REGISTERs: %d accepted, %d refused", okRegs(), failures)
	sc.settled(e)
	ends := sc.exactlyOneEnding(e.voice)
	for id, ev := range ends {
		sc.checkEnding(id, ev, outcome{status: "completed", endedBy: "remote", answered: true, sip: -1})
	}
	sc.check(len(ends) == 3, "%d inbound calls ended, want 3", len(ends))
}

// TestScenarioTrunkReaddress: Agency re-PUTs a trunk with a new address while calls are up
// and ringing on the old one. The live calls stay on the old address (its BYE, re-INVITE
// and RTP are still accepted; our BYE and CANCEL go there) and finish normally; new dials
// go to the new address only.
func TestScenarioTrunkReaddress(t *testing.T) {
	sc := newScenario(t)
	e := newEdge(t, edgeConfig{rtpPorts: scenarioPorts(), noRTP: 10 * time.Second})
	trX := newTrunk(t, simtrunk.Options{IP: "127.0.0.8", DisableTCP: true})
	trY := newTrunk(t, simtrunk.Options{IP: "127.0.0.9", DisableTCP: true})
	e.putTrunk(e.agencyCtl, "carrier", trunkSpec(trX, "udp"))

	type live struct {
		id, number string
		want       outcome
		delete     bool
	}
	var old []live
	for i := range 7 {
		n := fmt.Sprintf("+91994%07d", i+1)
		var s simtrunk.Script
		var l live
		switch {
		case i < 3: // the far end hangs up after the re-PUT, one after a re-INVITE
			s = answered(100*time.Millisecond, 4*time.Second)
			s.ByeQ850 = 16
			if i == 0 {
				s.InDialog = []simtrunk.InDialogRequest{{After: 2500 * time.Millisecond, Method: siplib.INVITE}}
			}
			l.want = outcome{status: "completed", endedBy: "remote", answered: true, sip: -1, q850: 16, stop: "remote_hangup"}
		case i < 6: // Agency hangs up after the re-PUT
			s = answered(100*time.Millisecond, 0)
			l.want = outcome{status: "completed", endedBy: "local", answered: true, sip: -1, stop: "consumer_hangup"}
			l.delete = true
		default: // still ringing: Agency cancels after the re-PUT
			s = simtrunk.RingForever()
			l.want = outcome{status: "canceled", endedBy: "local", answered: false, sip: 487}
			l.delete = true
		}
		trX.SetScript(n, s)
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, "carrier", n, n))
		l.id, l.number = c.Id, n
		old = append(old, l)
	}
	for _, l := range old[:6] {
		_, err := e.agency.WaitEvent(ctxT(t, 10*time.Second), l.id, "answer")
		sc.must(err == nil, "%s not answered: %v", l.number, err)
	}
	waitRinging(t, trX, old[6].number)

	rePUT := time.Now()
	e.putTrunk(e.agencyCtl, "carrier", trunkSpec(trY, "udp"))
	time.Sleep(500 * time.Millisecond)
	for _, l := range old {
		if l.delete {
			hr, err := e.agencyCtl.Hangup(context.Background(), l.id)
			sc.check(err == nil && hr.StatusCode() == http.StatusAccepted, "DELETE %s: %v %v", l.number, err, hr)
		}
	}
	// New dials go to the new address.
	trY.SetDefaultScript(answered(100*time.Millisecond, time.Second))
	var fresh []string
	for i := range 5 {
		n := fmt.Sprintf("+91995%07d", i+1)
		fresh = append(fresh, mustDial(t, e.agencyCtl, dialReq(e.agency, "carrier", n, n)).Id)
		waitCall(t, trY, n)
	}
	for _, l := range old {
		ev, err := e.agency.WaitHangup(ctxT(t, 20*time.Second), l.id)
		if sc.check(err == nil, "old call %s: no hangup: %v", l.number, err) {
			sc.checkEnding("old call "+l.number, ev, l.want)
			if l.want.stop != "" {
				sc.checkStop("old call "+l.number, e.agency, l.id, l.want.stop)
			}
		}
		c := waitCall(t, trX, l.number)
		st, err := c.WaitEnded(ctxT(t, 10*time.Second))
		sc.check(err == nil, "old call %s did not end at the old address: %v", l.number, err)
		if l.delete && l.want.answered {
			sc.check(st.EndedBy == "peer", "old call %s: BYE not received at the old address (%s)", l.number, st.EndedBy)
		}
		if !l.want.answered {
			_, err := c.WaitMessage(ctxT(t, 5*time.Second), simtrunk.Received(siplib.CANCEL))
			sc.check(err == nil, "old call %s: CANCEL not received at the old address: %v", l.number, err)
		}
		if l.want.answered {
			r, _ := c.RTP()
			sc.check(r.LastRecv.After(rePUT), "old call %s: no RTP from the edge after the re-PUT", l.number)
		}
		if l.number == old[0].number {
			st := c.State()
			sc.check(len(st.InDialog) == 1 && st.InDialog[0].Status == 200, "re-INVITE from the old address: %+v", st.InDialog)
		}
	}
	for _, id := range fresh {
		hangup(t, e.agency, id, "completed", "", "remote")
	}
	sc.check(len(trX.Calls()) == len(old), "old address saw %d calls, want %d", len(trX.Calls()), len(old))
	sc.check(len(trY.Calls()) == len(fresh), "new address saw %d calls, want %d", len(trY.Calls()), len(fresh))
	sc.calls.Add(int64(len(old) + len(fresh)))
	sc.settled(e)
	ends := sc.exactlyOneEnding(e.agency)
	sc.check(len(ends) == len(old)+len(fresh), "%d endings", len(ends))
	sc.callbacksConsistent(e, e.agency, "ringing", "answer", "hangup")
}
