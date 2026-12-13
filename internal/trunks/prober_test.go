package trunks

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/core"
)

func TestHealthApply(t *testing.T) {
	ok := Outcome{Result: ResultOK, SIPStatus: 200}
	fail := Outcome{Result: ResultTimeout}
	rej := Outcome{Result: ResultRejected, SIPStatus: 503}
	tests := []struct {
		name     string
		seq      []Outcome
		want     State
		failures int
		lastSIP  int
		lastRes  ProbeResult
	}{
		{"first success", []Outcome{ok}, StateUp, 0, 200, ResultOK},
		{"one failure stays unknown", []Outcome{fail}, StateUnknown, 1, 0, ResultTimeout},
		{"two failures stay unknown", []Outcome{fail, rej}, StateUnknown, 2, 503, ResultRejected},
		{"three failures down", []Outcome{fail, rej, fail}, StateDown, 3, 0, ResultTimeout},
		{"up then two failures stays up", []Outcome{ok, fail, fail}, StateUp, 2, 0, ResultTimeout},
		{"up then three failures down", []Outcome{ok, fail, fail, rej}, StateDown, 3, 503, ResultRejected},
		{"down then one success up", []Outcome{fail, fail, fail, fail, ok}, StateUp, 0, 200, ResultOK},
		{"success resets the count", []Outcome{ok, fail, fail, ok, fail, fail}, StateUp, 2, 0, ResultTimeout},
		{"error counts", []Outcome{{Result: ResultError}, {Result: ResultError}, {Result: ResultError}}, StateDown, 3, 0, ResultError},
	}
	at := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := Health{State: StateUnknown}
			for _, o := range tt.seq {
				h = h.apply(o, at)
			}
			if h.State != tt.want || h.ConsecutiveFailures != tt.failures || h.LastSIPStatus != tt.lastSIP || h.LastResult != tt.lastRes || !h.LastCheckedAt.Equal(at) {
				t.Fatalf("health %+v", h)
			}
		})
	}
}

type stateLog struct {
	mu      sync.Mutex
	changes []StateChange
}

func (l *stateLog) add(_ core.TrunkKey, c StateChange) {
	l.mu.Lock()
	l.changes = append(l.changes, c)
	l.mu.Unlock()
}

func (l *stateLog) transitions() [][2]State {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([][2]State, len(l.changes))
	for i, c := range l.changes {
		out[i] = [2]State{c.From, c.To}
	}
	return out
}

// probeRig is a registry with a fake prober, a fake clock and a fixed
// jitter (the interval itself, recorded with its first flag).
type probeRig struct {
	r      *Registry
	clock  *fakeClock
	prober *fakeProber
	states *stateLog

	mu      sync.Mutex
	jitters []bool
}

func newProbeRig(t *testing.T) *probeRig {
	rig := &probeRig{clock: newFakeClock(), prober: &fakeProber{}, states: &stateLog{}}
	rig.r, _ = newTestRegistry(t, newResolver("sip.carrier.test", []netip.Addr{pubA}), func(c *Config) {
		c.Clock = rig.clock
		c.Prober = rig.prober
		c.OnStateChange = rig.states.add
		c.Jitter = func(interval time.Duration, first bool) time.Duration {
			rig.mu.Lock()
			rig.jitters = append(rig.jitters, first)
			rig.mu.Unlock()
			return interval
		}
	})
	return rig
}

// tick waits for the probe loop to sleep, advances the clock by d and waits
// until the prober has been called n times in total and that probe has been
// applied.
func (rig *probeRig) tick(t *testing.T, d time.Duration, n int) {
	t.Helper()
	rig.tickWith(t, d, n, 1)
}

// tickWith is tick when the fake clock holds sleepers in total (stale ones
// of stopped loops included).
func (rig *probeRig) tickWith(t *testing.T, d time.Duration, n, sleepers int) {
	t.Helper()
	waitFor(t, "probe loop asleep", func() bool { return rig.clock.pending() == sleepers })
	rig.clock.Advance(d)
	waitFor(t, "probe sent", func() bool { return rig.prober.callCount() == n })
	waitFor(t, "probe applied", func() bool {
		rig.r.mu.RLock()
		defer rig.r.mu.RUnlock()
		for _, rec := range rig.r.trunks {
			if len(rec.flights) > 0 {
				return false
			}
		}
		return true
	})
}

func (rig *probeRig) state(t *testing.T, id string) Trunk {
	t.Helper()
	v, ok := rig.r.Get(agency, id)
	if !ok {
		t.Fatalf("trunk %s missing", id)
	}
	return v
}

func TestProbeLoopStateMachine(t *testing.T) {
	rig := newProbeRig(t)
	key := core.TrunkKey{Consumer: agency, ID: "main"}
	spec := validSpec()
	spec.Options = &OptionsSpec{IntervalS: ptr(30)}
	mustPut(t, rig.r, agency, "main", spec)
	if v := rig.state(t, "main"); v.State != StateUnknown || v.OptionsStatus.LastResult != nil {
		t.Fatalf("before first probe: %+v", v.OptionsStatus)
	}
	if err := rig.r.Dialable(key); err != nil {
		t.Fatalf("unknown trunk must be dialable: %v", err)
	}

	timeout := Outcome{Result: ResultTimeout}
	busy := Outcome{Result: ResultRejected, SIPStatus: 503, RTT: 40 * time.Millisecond}
	rig.prober.script(
		Outcome{Result: ResultOK, SIPStatus: 200, RTT: 23 * time.Millisecond},
		timeout, busy, timeout, // down after the third
		timeout, // stays down
		Outcome{Result: ResultOK, SIPStatus: 404}, // any final but 408/503 is alive
	)
	step := 30 * time.Second
	steps := []struct {
		state    State
		failures int
		dialErr  error
	}{
		{StateUp, 0, nil},
		{StateUp, 1, nil},
		{StateUp, 2, nil},
		{StateDown, 3, ErrTrunkDown},
		{StateDown, 4, ErrTrunkDown},
		{StateUp, 0, nil},
	}
	for i, s := range steps {
		rig.tick(t, step, i+1)
		v := rig.state(t, "main")
		if v.State != s.state || v.OptionsStatus.ConsecutiveFailures != s.failures {
			t.Fatalf("step %d: state %s failures %d, want %s %d", i, v.State, v.OptionsStatus.ConsecutiveFailures, s.state, s.failures)
		}
		if err := rig.r.Dialable(key); !errors.Is(err, s.dialErr) {
			t.Fatalf("step %d: Dialable = %v, want %v", i, err, s.dialErr)
		}
		if _, err := rig.r.DialTarget(key); !errors.Is(err, s.dialErr) {
			t.Fatalf("step %d: DialTarget = %v, want %v", i, err, s.dialErr)
		}
		if i == 0 {
			os := v.OptionsStatus
			if *os.LastResult != ResultOK || *os.LastSIPStatus != 200 || *os.RTTMs != 23 || os.LastCheckedAt.String() != "2026-12-08T10:14:30.000Z" {
				t.Fatalf("options status %+v", os)
			}
			b, _ := json.Marshal(v)
			if err := contract.ValidateComponent("Trunk", b); err != nil {
				t.Fatalf("view after probe: %v", err)
			}
		}
		if i == 2 {
			if os := v.OptionsStatus; *os.LastResult != ResultRejected || *os.LastSIPStatus != 503 || *os.RTTMs != 40 {
				t.Fatalf("options status after 503: %+v", os)
			}
		}
		if i == 3 && (v.OptionsStatus.LastSIPStatus != nil || v.OptionsStatus.RTTMs != nil) {
			t.Fatalf("timeout must have null status and rtt: %+v", v.OptionsStatus)
		}
	}
	want := [][2]State{{StateUnknown, StateUp}, {StateUp, StateDown}, {StateDown, StateUp}}
	if got := rig.states.transitions(); len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("transitions %v, want %v", got, want)
	}
	if c := rig.prober.lastCall(); c.kind != KindOptions || c.target.Key != key || c.target.Addresses[0] != pubA {
		t.Fatalf("probe call %+v", c)
	}
	rig.mu.Lock()
	jitters := append([]bool(nil), rig.jitters...)
	rig.mu.Unlock()
	if len(jitters) < 2 || !jitters[0] || jitters[1] {
		t.Fatalf("jitter first flags %v", jitters)
	}
}

func TestRePutResetsStateAndSchedule(t *testing.T) {
	rig := newProbeRig(t)
	key := core.TrunkKey{Consumer: agency, ID: "main"}
	mustPut(t, rig.r, agency, "main", validSpec())
	rig.prober.script(Outcome{Result: ResultTimeout}, Outcome{Result: ResultTimeout}, Outcome{Result: ResultTimeout})
	for i := 1; i <= 3; i++ {
		rig.tick(t, 30*time.Second, i)
	}
	if err := rig.r.Dialable(key); !errors.Is(err, ErrTrunkDown) {
		t.Fatalf("Dialable = %v", err)
	}
	// A re-PUT that changes the trunk starts over: unknown, dialable, new loop (old one
	// gone). An identical PUT changes nothing (TestIdenticalPutIsNoop).
	changed := validSpec()
	changed.MaxChannels++
	v := mustPut(t, rig.r, agency, "main", changed)
	if v.State != StateUnknown || v.OptionsStatus.ConsecutiveFailures != 0 {
		t.Fatalf("after re-PUT: %s %+v", v.State, v.OptionsStatus)
	}
	if err := rig.r.Dialable(key); err != nil {
		t.Fatalf("Dialable after re-PUT = %v", err)
	}
	rig.tickWith(t, 30*time.Second, 4, 2) // the old loop's sleeper is still registered
	if v := rig.state(t, "main"); v.State != StateUp {
		t.Fatalf("state %s", v.State)
	}
}

func TestOptionsDisabledNeverProbes(t *testing.T) {
	rig := newProbeRig(t)
	spec := validSpec()
	spec.Options = &OptionsSpec{Enabled: ptr(false)}
	mustPut(t, rig.r, agency, "main", spec)
	if rig.clock.pending() != 0 {
		t.Fatal("a probe loop was started")
	}
	rig.clock.Advance(time.Hour)
	if rig.prober.callCount() != 0 {
		t.Fatal("probed a trunk with options disabled")
	}
	// Check still probes on demand.
	res, err := rig.r.Check(context.Background(), agency, "main")
	if err != nil || res.Result != ResultOK || res.Kind != KindOptions || res.TrunkState != StateUp {
		t.Fatalf("Check = %+v, %v", res, err)
	}
}

func TestDeleteAndCloseStopLoops(t *testing.T) {
	rig := newProbeRig(t)
	mustPut(t, rig.r, agency, "a", validSpec())
	mustPut(t, rig.r, agency, "b", validSpec())
	waitFor(t, "two loops", func() bool { return rig.clock.pending() == 2 })
	if err := rig.r.Delete(agency, "a"); err != nil {
		t.Fatal(err)
	}
	rig.r.Close() // waits for the loops: a hang here fails the test by timeout
	rig.clock.Advance(time.Hour)
	if n := rig.prober.callCount(); n != 0 {
		t.Fatalf("probes after Close: %d", n)
	}
	// Puts after Close store trunks but start nothing.
	mustPut(t, rig.r, agency, "c", validSpec())
	if _, err := rig.r.Check(context.Background(), agency, "c"); err != nil {
		t.Fatalf("Check after Close: %v", err)
	}
}

func TestCheck(t *testing.T) {
	rig := newProbeRig(t)
	opts := validSpec()
	opts.Options = &OptionsSpec{Enabled: ptr(false)}
	mustPut(t, rig.r, agency, "opts", opts)
	reg := validSpec()
	reg.Options = &OptionsSpec{Enabled: ptr(false)}
	reg.Register = &RegisterSpec{Enabled: true}
	mustPut(t, rig.r, agency, "reg", reg)

	rig.prober.script(Outcome{Result: ResultOK, SIPStatus: 200, RTT: 41 * time.Millisecond})
	res, err := rig.r.Check(context.Background(), agency, "reg")
	if err != nil {
		t.Fatal(err)
	}
	if res.Kind != KindRegister || res.Result != ResultOK || *res.SIPStatus != 200 || *res.RTTMs != 41 || res.TrunkState != StateUp || res.TrunkID != "reg" {
		t.Fatalf("register check %+v", res)
	}
	if c := rig.prober.lastCall(); c.kind != KindRegister || !c.target.Register.Enabled {
		t.Fatalf("probe call %+v", c)
	}
	b, _ := json.Marshal(res)
	if err := contract.ValidateComponent("TrunkCheckResult", b); err != nil {
		t.Fatalf("check result schema: %v\n%s", err, b)
	}

	rig.prober.script(Outcome{Result: ResultTimeout})
	res, err = rig.r.Check(context.Background(), agency, "opts")
	if err != nil || res.Kind != KindOptions || res.Result != ResultTimeout || res.SIPStatus != nil || res.RTTMs != nil || res.TrunkState != StateUnknown {
		t.Fatalf("options check %+v %v", res, err)
	}
	b, _ = json.Marshal(res)
	if err := contract.ValidateComponent("TrunkCheckResult", b); err != nil {
		t.Fatalf("check result schema: %v\n%s", err, b)
	}
	// The check counted as a failure.
	if v := rig.state(t, "opts"); v.OptionsStatus.ConsecutiveFailures != 1 {
		t.Fatalf("failures %d", v.OptionsStatus.ConsecutiveFailures)
	}
}

func TestCheckJoinsProbeInFlight(t *testing.T) {
	rig := newProbeRig(t)
	gate := make(chan struct{})
	rig.prober.gate = gate
	spec := validSpec()
	spec.Options = &OptionsSpec{Enabled: ptr(false)}
	mustPut(t, rig.r, agency, "main", spec)

	var wg sync.WaitGroup
	results := make([]CheckResult, 3)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := rig.r.Check(context.Background(), agency, "main")
			if err != nil {
				t.Error(err)
			}
			results[i] = res
		}()
	}
	waitFor(t, "first probe", func() bool { return rig.prober.callCount() == 1 })
	// Give the other Checks time to join the flight.
	time.Sleep(20 * time.Millisecond)
	close(gate)
	wg.Wait()
	if n := rig.prober.callCount(); n != 1 {
		t.Fatalf("probes sent = %d, want 1", n)
	}
	for _, res := range results {
		if res.Result != ResultOK || res.TrunkState != StateUp {
			t.Fatalf("result %+v", res)
		}
	}
	if v := rig.state(t, "main"); v.OptionsStatus.LastResult == nil {
		t.Fatal("probe not applied")
	}
}

func TestCheckCallerGoneDoesNotCountAsFailure(t *testing.T) {
	rig := newProbeRig(t)
	gate := make(chan struct{})
	rig.prober.gate = gate
	spec := validSpec()
	spec.Options = &OptionsSpec{Enabled: ptr(false)}
	mustPut(t, rig.r, agency, "main", spec)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := rig.r.Check(ctx, agency, "main")
		done <- err
	}()
	waitFor(t, "probe", func() bool { return rig.prober.callCount() == 1 })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Check = %v", err)
	}
	close(gate) // the probe itself completes and is applied
	waitFor(t, "probe applied", func() bool { return rig.state(t, "main").State == StateUp })
}

func TestCheckStaleProbeIgnoredAfterRePut(t *testing.T) {
	rig := newProbeRig(t)
	gate := make(chan struct{})
	rig.prober.gate = gate
	spec := validSpec()
	spec.Options = &OptionsSpec{Enabled: ptr(false)}
	mustPut(t, rig.r, agency, "main", spec)
	done := make(chan CheckResult, 1)
	go func() {
		res, _ := rig.r.Check(context.Background(), agency, "main")
		done <- res
	}()
	waitFor(t, "probe", func() bool { return rig.prober.callCount() == 1 })
	spec.MaxChannels++                      // a changed trunk; an identical PUT is a no-op
	mustPut(t, rig.r, agency, "main", spec) // cancels the old probe
	<-done
	close(gate)
	if v := rig.state(t, "main"); v.State != StateUnknown || v.OptionsStatus.LastResult != nil {
		t.Fatalf("stale probe applied: %s %+v", v.State, v.OptionsStatus)
	}
}

func TestCheckWithoutProber(t *testing.T) {
	r, _ := newTestRegistry(t, newResolver("sip.carrier.test", []netip.Addr{pubA}), nil)
	mustPut(t, r, agency, "main", validSpec())
	res, err := r.Check(context.Background(), agency, "main")
	if err != nil || res.Result != ResultError || res.TrunkState != StateUnknown {
		t.Fatalf("Check = %+v, %v", res, err)
	}
}

func TestDefaultJitter(t *testing.T) {
	const interval = 30 * time.Second
	for range 1000 {
		if d := defaultJitter(interval, true); d < 0 || d >= interval {
			t.Fatalf("first jitter %v out of [0, %v)", d, interval)
		}
		if d := defaultJitter(interval, false); d < 27*time.Second || d > 33*time.Second {
			t.Fatalf("jitter %v out of 30 s ± 10 %%", d)
		}
	}
	if defaultJitter(0, true) != 0 || defaultJitter(5, false) != 5 {
		t.Fatal("degenerate intervals")
	}
}

// A panic in a probe (it reads the trunk's response) is contained: the probe counts as an
// error, the registry keeps serving and the next probe runs (audit DOS-7).
func TestProbePanicIsAnError(t *testing.T) {
	var n atomic.Int32
	core.SetPanicCounter(func(c string) {
		if c == core.ComponentTrunks {
			n.Add(1)
		}
	})
	t.Cleanup(func() { core.SetPanicCounter(nil) })
	rig := newProbeRig(t)
	spec := validSpec()
	spec.Options = &OptionsSpec{Enabled: ptr(false)}
	mustPut(t, rig.r, agency, "main", spec)
	rig.prober.mu.Lock()
	rig.prober.panics = 1
	rig.prober.mu.Unlock()
	res, err := rig.r.Check(context.Background(), agency, "main")
	if err != nil {
		t.Fatal(err)
	}
	if res.Result != ResultError || n.Load() != 1 {
		t.Fatalf("check after a probe panic: %+v, %d counted", res, n.Load())
	}
	res, err = rig.r.Check(context.Background(), agency, "main")
	if err != nil || res.Result != ResultOK {
		t.Fatalf("next check: %+v, %v", res, err)
	}
}
