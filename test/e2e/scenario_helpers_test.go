//go:build scenario

package e2e

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"net/http"
	"runtime"
	"runtime/pprof"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// Scenario tests (build tag "scenario", `make scenario`) are multi-call stories that mirror
// how Agency (predictive dialler) and MagickVoice core (AI calls, announcements) use the
// edge. Each one runs alone (no t.Parallel) so that it can check, at the end, that nothing
// leaked: no live call, a full RTP port pool, sip_calls_active back to 0 and no goroutine
// left behind once the edge, trunks and consumers are closed.

// scenarioSlot hands out RTP port ranges below the ones the plain e2e suite uses
// (20000-31999), so a scenario never competes with a concurrent `make e2e`.
var scenarioSlot atomic.Int32

func scenarioPorts() config.PortRange {
	n := int(scenarioSlot.Add(1)-1) % 10
	lo := 12000 + n*400
	return config.PortRange{Min: lo, Max: lo + 399}
}

// scenario collects the checks, latencies and call counts of one story and reports them.
type scenario struct {
	t      *testing.T
	start  time.Time
	checks atomic.Int64
	fails  atomic.Int64
	calls  atomic.Int64

	mu    sync.Mutex
	lat   map[string][]time.Duration
	notes []string
}

// newScenario starts a story. Call it before building any edge, trunk or consumer: its
// cleanup runs last and checks for leaked goroutines.
func newScenario(t *testing.T) *scenario {
	t.Helper()
	sc := &scenario{t: t, start: time.Now(), lat: map[string][]time.Duration{}}
	base := runtime.NumGoroutine()
	t.Cleanup(func() {
		sc.checkGoroutines(base)
		sc.report()
	})
	return sc
}

// check counts one assertion and reports it when it fails.
func (sc *scenario) check(ok bool, format string, args ...any) bool {
	sc.t.Helper()
	sc.checks.Add(1)
	if !ok {
		sc.fails.Add(1)
		sc.t.Errorf(format, args...)
	}
	return ok
}

// must is check that stops the test.
func (sc *scenario) must(ok bool, format string, args ...any) {
	sc.t.Helper()
	sc.checks.Add(1)
	if !ok {
		sc.fails.Add(1)
		sc.t.Fatalf(format, args...)
	}
}

// observe records one latency sample under name.
func (sc *scenario) observe(name string, d time.Duration) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	sc.lat[name] = append(sc.lat[name], d)
}

// note adds a line to the scenario report.
func (sc *scenario) note(format string, args ...any) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	sc.notes = append(sc.notes, fmt.Sprintf(format, args...))
}

func percentile(ds []time.Duration, p float64) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	s := slices.Clone(ds)
	slices.Sort(s)
	i := int(math.Ceil(p*float64(len(s)))) - 1
	return s[max(0, min(i, len(s)-1))]
}

func (sc *scenario) report() {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "SCENARIO %s: runtime %s, calls %d, checks %d (%d failed)",
		sc.t.Name(), time.Since(sc.start).Round(100*time.Millisecond), sc.calls.Load(), sc.checks.Load(), sc.fails.Load())
	names := make([]string, 0, len(sc.lat))
	for n := range sc.lat {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		ds := sc.lat[n]
		fmt.Fprintf(&b, "\n  %-28s n=%-4d p50=%-8s p95=%-8s max=%s", n, len(ds),
			percentile(ds, .5).Round(time.Millisecond), percentile(ds, .95).Round(time.Millisecond),
			percentile(ds, 1).Round(time.Millisecond))
	}
	for _, n := range sc.notes {
		b.WriteString("\n  " + n)
	}
	sc.t.Log(b.String())
}

// checkGoroutines waits for the goroutine count to fall back to the scenario's baseline.
func (sc *scenario) checkGoroutines(base int) {
	if tr, ok := http.DefaultTransport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
	const slack = 3
	deadline := time.Now().Add(20 * time.Second)
	n := runtime.NumGoroutine()
	for n > base+slack && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		n = runtime.NumGoroutine()
	}
	sc.checks.Add(1)
	if n > base+slack {
		sc.fails.Add(1)
		var buf bytes.Buffer
		_ = pprof.Lookup("goroutine").WriteTo(&buf, 1)
		sc.t.Errorf("goroutine leak: %d goroutines after the scenario, %d before\n%s", n, base, buf.String())
	}
}

// settled checks that every call of e has ended and released its resources: no live call
// in the manager, sip_calls_active 0 for every series, and a full RTP port pool.
func (sc *scenario) settled(e *edge) {
	sc.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		free, size := e.app.RTPPorts()
		if e.app.Calls().Active() == 0 && free == size && metricSum(e.metrics(sc.t), "sip_calls_active") == 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	sc.check(e.app.Calls().Active() == 0, "%d calls still live", e.app.Calls().Active())
	free, size := e.app.RTPPorts()
	sc.check(free == size, "RTP port pool: %d of %d pairs free", free, size)
	sc.check(metricSum(e.metrics(sc.t), "sip_calls_active") == 0, "sip_calls_active = %v",
		metricSum(e.metrics(sc.t), "sip_calls_active"))
}

// metricSum adds every series of name (all label sets) whose labels contain each fragment.
func metricSum(text, name string, labels ...string) float64 {
	var sum float64
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(line, name+"{") && !strings.HasPrefix(line, name+" ") {
			continue
		}
		ok := true
		for _, l := range labels {
			ok = ok && strings.Contains(line, l)
		}
		if !ok {
			continue
		}
		var v float64
		if _, err := fmt.Sscan(line[strings.LastIndexByte(line, ' ')+1:], &v); err == nil {
			sum += v
		}
	}
	return sum
}

// terminalEvent is the event that ends a call's story for the consumer.
func terminalEvent(e fakeconsumer.Event) bool {
	return e.Event == "hangup" || e.Event == "inbound-status"
}

// exactlyOneEnding checks, for every call the consumer heard about, that exactly one
// hangup or inbound-status arrived, that it is the last event except a recording, and that
// sequences run 1..n. It returns the terminal events by call id.
func (sc *scenario) exactlyOneEnding(fc *fakeconsumer.Consumer) map[string]fakeconsumer.Event {
	sc.t.Helper()
	byCall := map[string][]fakeconsumer.Event{}
	for _, ev := range fc.Events("") {
		byCall[ev.CallID] = append(byCall[ev.CallID], ev)
	}
	out := map[string]fakeconsumer.Event{}
	for id, evs := range byCall {
		sort.Slice(evs, func(i, j int) bool { return evs[i].Sequence < evs[j].Sequence })
		n, last := 0, -1
		for i, ev := range evs {
			if terminalEvent(ev) {
				n++
				last = i
				out[id] = ev
			}
		}
		sc.check(n == 1, "%s call %s: %d terminal events %v", fc.ID(), id, n, names(evs))
		sc.check(evs[0].Offer == (evs[0].Direction == "inbound"), "%s call %s: first event %s", fc.ID(), id, evs[0].Event)
		for i := last + 1; last >= 0 && i < len(evs); i++ {
			sc.check(evs[i].Event == "recording", "%s call %s: %s after the hangup", fc.ID(), id, evs[i].Event)
		}
		seqOK := true
		for i, ev := range evs {
			seqOK = seqOK && ev.Sequence == i+1
		}
		sc.check(seqOK, "%s call %s: sequences %v", fc.ID(), id, seqs(evs))
	}
	return out
}

func names(evs []fakeconsumer.Event) []string {
	out := make([]string, len(evs))
	for i, e := range evs {
		out[i] = e.Event
	}
	return out
}

func seqs(evs []fakeconsumer.Event) []int {
	out := make([]int, len(evs))
	for i, e := range evs {
		out[i] = e.Sequence
	}
	return out
}

// countEvents counts the consumer's distinct events named name.
func countEvents(fc *fakeconsumer.Consumer, name string) int {
	n := 0
	for _, ev := range fc.Events("") {
		if ev.Event == name {
			n++
		}
	}
	return n
}

// callbacksConsistent checks sip_callbacks_delivered_total against the events the consumer
// accepted, for each event name (delivered once each, so the counts are equal).
func (sc *scenario) callbacksConsistent(e *edge, fc *fakeconsumer.Consumer, events ...string) {
	sc.t.Helper()
	m := e.metrics(sc.t)
	for _, name := range events {
		got := metricSum(m, "sip_callbacks_delivered_total", `consumer="`+fc.ID()+`"`, `event="`+name+`"`)
		sc.check(int(got) == countEvents(fc, name), "sip_callbacks_delivered_total{%s,%s} = %v, consumer accepted %d",
			fc.ID(), name, got, countEvents(fc, name))
	}
}

// outcome is the expected ending of a call.
type outcome struct {
	status, reason, endedBy string
	answered                bool
	// sip is the expected sip_status (-1 null, 0 not checked); q850 likewise.
	sip, q850 int
	// stop is the expected stop frame reason ("" when no stream is expected).
	stop string
}

func (o outcome) String() string {
	return fmt.Sprintf("%s/%s/%s answered=%v", o.status, o.reason, o.endedBy, o.answered)
}

// checkEnding compares a hangup or inbound-status event with want.
func (sc *scenario) checkEnding(what string, ev fakeconsumer.Event, want outcome) bool {
	sc.t.Helper()
	answered, _ := ev.Fields["answered"].(bool)
	ok := sc.check(ev.Status() == want.status && ev.Reason() == want.reason && ev.String("ended_by") == want.endedBy &&
		answered == want.answered, "%s: ending %s/%s/%s answered=%v, want %s: %s", what,
		ev.Status(), ev.Reason(), ev.String("ended_by"), answered, want, ev.Body)
	if want.sip != 0 {
		ok = sc.check(sipStatus(ev) == want.sip, "%s: sip_status %d, want %d", what, sipStatus(ev), want.sip) && ok
	}
	if want.q850 != 0 {
		ok = sc.check(q850(ev) == want.q850, "%s: q850 %d, want %d", what, q850(ev), want.q850) && ok
	}
	return ok
}

// checkStop checks the last frame of the call's sockets is a stop with reason.
func (sc *scenario) checkStop(what string, fc *fakeconsumer.Consumer, callID, reason string) {
	sc.t.Helper()
	streams := fc.CallStreams(callID)
	if !sc.check(len(streams) > 0, "%s: no media socket", what) {
		return
	}
	last := streams[len(streams)-1]
	f, err := last.WaitFrame(ctxT(sc.t, 10*time.Second), fakeconsumer.IsEvent("stop"))
	sc.check(err == nil && f.Reason == reason, "%s: stop %q (%v), want %q", what, f.Reason, err, reason)
}

// initialInviteTimes returns the time each call's first INVITE reached tr.
func initialInviteTimes(tr *simtrunk.Trunk) []time.Time {
	var out []time.Time
	for _, c := range tr.Calls() {
		if c.Direction != simtrunk.Incoming {
			continue
		}
		for _, m := range c.Messages() {
			if m.Dir == simtrunk.DirIn && m.Request() != nil && m.Method() == "INVITE" {
				out = append(out, m.Time)
				break
			}
		}
	}
	slices.SortFunc(out, func(a, b time.Time) int { return a.Compare(b) })
	return out
}

// cpsViolation checks the token bucket bound on arrival times: any k consecutive INVITEs
// spanning d must satisfy k <= burst + cps*d (+ slack for scheduling noise). It returns
// a description of the worst window, or "" when none exceeds the bound, and the highest
// count seen in any 1 s window.
func cpsViolation(times []time.Time, cps float64, burst int, slack float64) (string, int) {
	worst, peak := "", 0
	worstExcess := 0.0
	for i := range times {
		for j := i; j < len(times); j++ {
			d := times[j].Sub(times[i]).Seconds()
			k := float64(j - i + 1)
			if d < 1 {
				peak = max(peak, j-i+1)
			}
			if excess := k - (float64(burst) + cps*d + slack); excess > worstExcess {
				worstExcess = excess
				worst = fmt.Sprintf("%d INVITEs in %.3f s (bound %.1f)", j-i+1, d, float64(burst)+cps*d)
			}
		}
	}
	return worst, peak
}

// pacer sends audio on a stream at real-time pace in chunks of irregular size, keeping at
// most ahead of the wall clock, until ctx ends or the stream closes. It returns the bytes
// sent.
func paceAudio(ctx context.Context, s *fakeconsumer.Stream, audio []byte, sizes func() int, ahead time.Duration) (int, error) {
	start := time.Now()
	sent := 0
	for sent < len(audio) {
		played := time.Since(start)
		queued := time.Duration(sent/8) * time.Millisecond
		if queued-played > ahead {
			select {
			case <-ctx.Done():
				return sent, ctx.Err()
			case <-s.Done():
				return sent, nil
			case <-time.After(queued - played - ahead + 10*time.Millisecond):
			}
			continue
		}
		n := min(sizes(), len(audio)-sent, fakeconsumer.MaxMediaBytes)
		if err := s.SendMedia(ctx, audio[sent:sent+n]); err != nil {
			return sent, err
		}
		sent += n
	}
	return sent, nil
}

// trunkCall finds the simulated trunk's call with this SIP Call-ID on any of trs.
func trunkCall(sipCallID string, trs ...*simtrunk.Trunk) *simtrunk.Call {
	for _, tr := range trs {
		if c := tr.Call(sipCallID); c != nil {
			return c
		}
	}
	return nil
}
