//go:build scenario

package e2e

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// campaignKind is one kind of outcome in the predictive campaign.
type campaignKind int

const (
	kAnswerRemoteBye   campaignKind = iota // callee talks, then hangs up
	kAnswerAgentHangup                     // agent ends the call (DELETE) at a random time
	kAnswerMaxDuration                     // nobody hangs up: max_duration_s ends it
	kEarlyHangup                           // callee answers and hangs up at once
	kBusy                                  // 486, cause 17
	kRingTimeout                           // rings until our ring timeout
	kNoAnswer480                           // 480, cause 19, after ringing
	kInvalidNumber                         // 404, cause 1
	kCongestion                            // 503, cause 34, after ringing
	kCongestionPre1xx                      // 503 before any 1xx: typed error, no callbacks
	kAbandon                               // Agency abandons while ringing (no agent free)
)

// campaignMix is the outcome mix of 200 dials: answer 35 %, busy 15 %, no answer 25 %,
// invalid number 10 %, congestion 10 %, early hangups 5 %.
var campaignMix = []struct {
	kind campaignKind
	n    int
}{
	{kAnswerRemoteBye, 44}, {kAnswerAgentHangup, 22}, {kAnswerMaxDuration, 4},
	{kBusy, 30},
	{kRingTimeout, 25}, {kNoAnswer480, 25},
	{kInvalidNumber, 20},
	{kCongestion, 10}, {kCongestionPre1xx, 10},
	{kEarlyHangup, 5}, {kAbandon, 5},
}

const (
	agentByte  = 0x2a // the agent's voice towards the callee
	calleeByte = 0x9b // the callee's voice (trunk pattern)
)

type campaignCall struct {
	i      int
	kind   campaignKind
	number string
	trunk  string
	script simtrunk.Script
	want   outcome
	// hangupAfter is the agent's talk time before DELETE (kAnswerAgentHangup).
	hangupAfter time.Duration
	dtmf        bool

	// Filled while the call runs.
	callID  string
	dialAt  time.Time
	refused map[string]int // CPS refusals by limit, retried after retry_after_s
}

func ms(r *rand.Rand, lo, hi int) time.Duration {
	return time.Duration(lo+r.IntN(hi-lo+1)) * time.Millisecond
}

// planCampaign builds the 200 calls in a shuffled order.
func planCampaign(r *rand.Rand) []*campaignCall {
	var out []*campaignCall
	for _, m := range campaignMix {
		for range m.n {
			out = append(out, &campaignCall{kind: m.kind})
		}
	}
	r.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	media := simtrunk.Media{Mode: simtrunk.MediaPattern, Pattern: []byte{calleeByte}, Capture: 600}
	for i, c := range out {
		c.i = i
		c.number = fmt.Sprintf("+91990%07d", i+1)
		c.trunk = []string{"trunk-a", "trunk-b"}[i%2]
		ring := ms(r, 200, 1500)
		ringing := []simtrunk.Provisional{{Code: 180}}
		reject := func(code, cause int) simtrunk.Script {
			return simtrunk.Script{Provisionals: ringing, Final: simtrunk.Final{Code: code, Q850: cause, After: ring}}
		}
		answer := func(bye time.Duration) simtrunk.Script {
			return simtrunk.Script{Provisionals: ringing, Final: simtrunk.Final{Code: 200, After: ring},
				Media: media, ByeAfter: bye, ByeQ850: 16}
		}
		switch c.kind {
		case kAnswerRemoteBye:
			c.script = answer(ms(r, 1500, 4000))
			if i%3 == 0 {
				c.dtmf = true
				c.script.Media.DTMF = []simtrunk.DTMF{{Digit: '1', At: 300 * time.Millisecond}, {Digit: '#', At: 800 * time.Millisecond}}
			}
			c.want = outcome{status: "completed", endedBy: "remote", answered: true, sip: -1, q850: 16, stop: "remote_hangup"}
		case kAnswerAgentHangup:
			c.script = answer(0)
			c.hangupAfter = ms(r, 300, 3000)
			c.want = outcome{status: "completed", endedBy: "local", answered: true, sip: -1, q850: -1, stop: "consumer_hangup"}
		case kAnswerMaxDuration:
			c.script = answer(0)
			c.want = outcome{status: "completed", reason: "max_duration", endedBy: "system", answered: true, sip: -1, stop: "max_duration"}
		case kEarlyHangup:
			c.script = answer(ms(r, 100, 400))
			c.want = outcome{status: "completed", endedBy: "remote", answered: true, sip: -1, q850: 16, stop: "remote_hangup"}
		case kBusy:
			c.script = reject(486, 17)
			c.want = outcome{status: "busy", endedBy: "remote", sip: 486, q850: 17}
		case kRingTimeout:
			c.script = simtrunk.RingForever()
			c.want = outcome{status: "no_answer", reason: "ring_timeout", endedBy: "system", q850: -1}
		case kNoAnswer480:
			c.script = reject(480, 19)
			c.script.Final.After = ms(r, 1000, 3000)
			c.want = outcome{status: "no_answer", endedBy: "remote", sip: 480, q850: 19}
		case kInvalidNumber:
			c.script = reject(404, 1)
			// At least 20 ms after the 180: sipgo handles each response on its own
			// goroutine, so a final sent microseconds after the 180 can overtake it and
			// the dial is then (correctly) a pre-1xx refusal.
			c.script.Final.After = ms(r, 20, 300)
			c.want = outcome{status: "failed", reason: "invalid_number", endedBy: "remote", sip: 404, q850: 1}
		case kCongestion:
			c.script = reject(503, 34)
			c.script.Final.After = ms(r, 20, 300) // see kInvalidNumber
			c.want = outcome{status: "failed", reason: "carrier_congestion", endedBy: "remote", sip: 503, q850: 34}
		case kCongestionPre1xx:
			c.script = simtrunk.Script{NoTrying: true, Final: simtrunk.Final{Code: 503}}
		case kAbandon:
			c.script = simtrunk.RingForever()
			c.want = outcome{status: "canceled", endedBy: "local", sip: 487, q850: -1}
		}
	}
	return out
}

// TestScenarioAgencyPredictiveCampaign: Agency runs a 200-dial predictive campaign over two
// trunks of 10 CPS each, launching dials in bursts above the trunk rate the way a
// predictive dialler does (it retries the dials refused trunk_cps after retry_after_s).
// The trunks answer with a realistic mix; agents stream audio both ways and get DTMF;
// Agency hangs up some calls at random times and abandons some while ringing; a few calls
// hit max_duration. Every call must end with exactly one, correctly classified hangup, the
// INVITE arrival times at each trunk must respect its token bucket, and the metrics must
// add up to the calls made.
func TestScenarioAgencyPredictiveCampaign(t *testing.T) {
	sc := newScenario(t)
	const trunkCPS = 10
	seed := uint64(time.Now().UnixNano())
	r := rand.New(rand.NewPCG(seed, 2026))
	sc.note("seed %d", seed)

	e := newEdge(t, edgeConfig{rtpPorts: scenarioPorts(), noRTP: 5 * time.Second,
		agencyMax: 120, globalChannels: 150, agencyCPS: 40})
	trA := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
	trB := newTrunk(t, simtrunk.Options{IP: "127.0.0.2", DisableTCP: true})
	trunksByID := map[string]*simtrunk.Trunk{"trunk-a": trA, "trunk-b": trB}
	for id, tr := range trunksByID {
		spec := trunkSpec(tr, "udp")
		spec.Cps = trunkCPS
		spec.MaxChannels = 80
		e.putTrunk(e.agencyCtl, id, spec)
	}
	plan := planCampaign(r)
	for _, c := range plan {
		trunksByID[c.trunk].SetScript(c.number, c.script)
	}

	var wg sync.WaitGroup
	start := time.Now()
	// The dialler launches 25 calls at the start of each second (12-13 per trunk against a
	// 10 CPS bucket).
	for i, c := range plan {
		if i > 0 && i%25 == 0 {
			time.Sleep(time.Until(start.Add(time.Duration(i/25) * time.Second)))
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			runCampaignCall(t, sc, e, c, trunksByID[c.trunk])
		}()
	}
	wg.Wait()
	sc.calls.Add(int64(len(plan)))
	sc.note("campaign of %d dials took %s", len(plan), time.Since(start).Round(100*time.Millisecond))

	// CPS: INVITE arrival times at each trunk respect the bucket (burst 10, 10/s), with one
	// call of slack for scheduling noise between the edge and the trunk's socket.
	for id, tr := range trunksByID {
		times := initialInviteTimes(tr)
		sc.check(len(times) == 100, "%s saw %d INVITEs, want 100", id, len(times))
		worst, peak := cpsViolation(times, trunkCPS, trunkCPS, 1)
		sc.check(worst == "", "%s: CPS exceeded: %s", id, worst)
		sc.note("%s: %d INVITEs, peak %d in any 1 s window (cps %d, burst %d)", id, len(times), peak, trunkCPS, trunkCPS)
	}
	refused := map[string]int{}
	for _, c := range plan {
		for l, n := range c.refused {
			refused[l] += n
		}
	}
	sc.note("dials refused for CPS and retried: %v", refused)

	sc.settled(e)
	ends := sc.exactlyOneEnding(e.agency)
	created := 0
	for _, c := range plan {
		if c.kind != kCongestionPre1xx {
			created++
			ev, ok := ends[c.callID]
			if sc.check(ok, "call %d (%v) %s has no hangup", c.i, c.kind, c.callID) {
				sc.checkEnding(fmt.Sprintf("call %d kind %d", c.i, c.kind), ev, c.want)
			}
		} else {
			sc.check(len(e.agency.Events(c.callID)) == 0, "pre-1xx call %s got callbacks %v", c.callID, e.agency.EventNames(c.callID))
		}
		// GET agrees with the callback (or the typed error) for every call.
		code, v := getCall(t, e.agencyCtl, c.callID)
		if sc.check(code == http.StatusOK && v != nil && v.Status != nil, "GET %s: %d", c.callID, code) {
			want := c.want.status
			if c.kind == kCongestionPre1xx {
				want = "failed"
			}
			sc.check(string(*v.Status) == want && v.State == "ended", "GET %s: %s/%v, want %s", c.callID, v.State, *v.Status, want)
		}
	}
	sc.check(len(ends) == created, "%d calls ended with callbacks, want %d", len(ends), created)

	// Metrics add up to the calls made.
	m := e.metrics(t)
	byResult := map[string]int{}
	finals := map[int]int{}
	for _, c := range plan {
		switch {
		case c.kind == kCongestionPre1xx:
			byResult["refused"]++
		case c.want.answered:
			byResult["answered"]++
		default:
			byResult[c.want.status]++
		}
		switch c.kind {
		case kRingTimeout, kAbandon:
			finals[487]++
		case kBusy:
			finals[486]++
		case kNoAnswer480:
			finals[480]++
		case kInvalidNumber:
			finals[404]++
		case kCongestion, kCongestionPre1xx:
			finals[503]++
		}
	}
	total := metricSum(m, "sip_invites_total", `consumer="agency"`, `direction="outbound"`)
	sc.check(int(total) == len(plan), "sip_invites_total = %v, want %d", total, len(plan))
	for res, n := range byResult {
		got := metricSum(m, "sip_invites_total", `consumer="agency"`, `result="`+res+`"`)
		sc.check(int(got) == n, "sip_invites_total{result=%s} = %v, want %d", res, got, n)
	}
	for code, n := range finals {
		got := metricSum(m, "sip_final_responses_total", `consumer="agency"`, fmt.Sprintf(`code="%d"`, code))
		sc.check(int(got) == n, "sip_final_responses_total{code=%d} = %v, want %d", code, got, n)
	}
	all := 0
	for l, n := range refused {
		got := metricSum(m, "sip_limit_refusals_total", `consumer="agency"`, `limit="`+l+`"`)
		sc.check(int(got) == n, "sip_limit_refusals_total{%s} = %v, Agency saw %d", l, got, n)
		all += n
	}
	sc.check(int(metricSum(m, "sip_limit_refusals_total")) == all, "sip_limit_refusals_total = %v, Agency saw %d (CPS only)",
		metricSum(m, "sip_limit_refusals_total"), all)
	sc.callbacksConsistent(e, e.agency, "ringing", "answer", "hangup")
	sc.check(countEvents(e.agency, "answer") == byResult["answered"], "answer callbacks %d, want %d",
		countEvents(e.agency, "answer"), byResult["answered"])
	sc.check(metricSum(m, "sip_media_ws_dropped_frames_total") == 0, "media frames dropped: %v",
		metricSum(m, "sip_media_ws_dropped_frames_total"))
	sc.note("rtp packets: received %v, sent %v, lost %v", metricSum(m, "sip_rtp_packets_received_total"),
		metricSum(m, "sip_rtp_packets_sent_total"), metricSum(m, "sip_rtp_packets_lost_total"))
}

// runCampaignCall is the dialler and the agent for one call.
func runCampaignCall(t *testing.T, sc *scenario, e *edge, c *campaignCall, tr *simtrunk.Trunk) {
	req := dialReq(e.agency, c.trunk, c.number, c.number)
	req.RingTimeoutS = ptr(5)
	if c.kind == kAnswerMaxDuration {
		req.MaxDurationS = ptr(10)
	}
	var res dialResult
	for {
		c.dialAt = time.Now()
		res = dial(t, e.agencyCtl, req, "")
		if res.err != nil && (res.err.Code == "capacity_exceeded" || res.err.Code == "quota_exceeded") &&
			(res.err.Details["limit"] == "trunk_cps" || res.err.Details["limit"] == "consumer_cps") {
			if c.refused == nil {
				c.refused = map[string]int{}
			}
			c.refused[res.err.Details["limit"].(string)]++
			wait := time.Second
			if res.err.RetryAfterS != nil {
				wait = time.Duration(*res.err.RetryAfterS) * time.Second
			}
			time.Sleep(wait)
			continue
		}
		break
	}
	what := fmt.Sprintf("call %d (%s, kind %d)", c.i, c.number, c.kind)
	if c.kind == kCongestionPre1xx {
		if sc.check(res.status == http.StatusBadGateway && res.err != nil && res.err.Code == "refused" &&
			intOr(res.err.SIPStatus, 0) == 503, "%s: %d %s, want 502 refused 503", what, res.status, res.body) {
			c.callID, _ = res.err.Details["call_id"].(string)
			sc.check(res.err.Details["call_status"] == "failed" && res.err.Details["call_reason"] == "carrier_congestion",
				"%s: details %v", what, res.err.Details)
		}
		return
	}
	if !sc.check(res.status == http.StatusCreated, "%s: dial %d %s", what, res.status, res.body) {
		return
	}
	sc.observe("dial→201 (incl. CPS wait)", time.Since(c.dialAt))
	c.callID = res.call.Id
	ctx := ctxT(t, 60*time.Second)

	switch c.kind {
	case kAbandon:
		if _, err := e.agency.WaitEvent(ctx, c.callID, "ringing"); !sc.check(err == nil, "%s: no ringing: %v", what, err) {
			return
		}
		time.Sleep(time.Duration(200+c.i%800) * time.Millisecond)
		hr, err := e.agencyCtl.Hangup(ctx, c.callID)
		sc.check(err == nil && hr.StatusCode() == http.StatusAccepted, "%s: DELETE %v %v", what, err, hr)
	case kAnswerRemoteBye, kAnswerAgentHangup, kAnswerMaxDuration, kEarlyHangup:
		runAgent(t, sc, e, c, tr, what)
	}
	if _, err := e.agency.WaitHangup(ctx, c.callID); err != nil {
		sc.check(false, "%s: no hangup: %v; events %v", what, err, e.agency.EventNames(c.callID))
		return
	}
	names := e.agency.EventNames(c.callID)
	want := []string{"ringing", "hangup"}
	if c.want.answered {
		want = []string{"ringing", "answer", "hangup"}
	}
	sc.check(fmt.Sprint(names) == fmt.Sprint(want), "%s: events %v, want %v", what, names, want)
	if c.want.stop != "" {
		sc.checkStop(what, e.agency, c.callID, c.want.stop)
	} else {
		sc.check(len(e.agency.CallStreams(c.callID)) == 0, "%s: a socket was opened for an unanswered call", what)
	}
}

// runAgent is the agent's side of an answered call: audio to the callee until the stream
// stops, DTMF expected on some calls, DELETE at a random time on others.
func runAgent(t *testing.T, sc *scenario, e *edge, c *campaignCall, tr *simtrunk.Trunk, what string) {
	ctx := ctxT(t, 60*time.Second)
	s, err := e.agency.WaitStream(ctx, c.number)
	if !sc.check(err == nil, "%s: no stream: %v", what, err) {
		return
	}
	start, err := s.WaitFrame(ctx, fakeconsumer.IsEvent("start"))
	if !sc.check(err == nil, "%s: no start: %v", what, err) {
		return
	}
	if tc := tr.Call(sipCallIDOf(t, e, c.callID)); tc != nil {
		if st := tc.State(); !st.AnsweredAt.IsZero() {
			sc.observe("answer(200 sent)→WS start", start.ReceivedAt.Sub(st.AnsweredAt))
		}
	}
	var talk sync.WaitGroup
	talk.Add(1)
	go func() {
		defer talk.Done()
		voice := bytes.Repeat([]byte{agentByte}, 8*60_000)
		_, _ = paceAudio(ctx, s, voice, func() int { return 800 }, 200*time.Millisecond)
	}()
	if c.dtmf {
		for _, d := range []string{"1", "#"} {
			_, err := s.WaitFrame(ctxT(t, 5*time.Second), func(f fakeconsumer.Frame) bool { return f.Event == "dtmf" && f.Digit == d })
			sc.check(err == nil, "%s: no dtmf %s: %v", what, d, err)
		}
	}
	if c.kind == kAnswerAgentHangup {
		time.Sleep(c.hangupAfter)
		hr, err := e.agencyCtl.Hangup(ctx, c.callID)
		sc.check(err == nil && hr.StatusCode() == http.StatusAccepted, "%s: DELETE %v %v", what, err, hr)
	}
	_ = s.WaitDone(ctx)
	talk.Wait()
	// Audio went both ways on calls long enough to carry it.
	if c.kind != kEarlyHangup {
		sc.check(s.Count("media") > 0, "%s: no callee audio on the stream", what)
		if tc := tr.Call(sipCallIDOf(t, e, c.callID)); sc.check(tc != nil, "%s: trunk call not found", what) {
			_, pkts := tc.RTP()
			agent := 0
			for _, p := range pkts {
				if len(p.Payload) > 0 && p.Payload[0] == agentByte {
					agent++
				}
			}
			sc.check(agent > 0, "%s: the callee never heard the agent (%d packets)", what, len(pkts))
		}
	}
}

// sipCallIDOf reads the call's SIP Call-ID from the control API.
func sipCallIDOf(t *testing.T, e *edge, callID string) string {
	_, v := getCall(t, e.agencyCtl, callID)
	if v == nil {
		return ""
	}
	return v.SipCallId
}
