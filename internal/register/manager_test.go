package register

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/trunks"
)

var mainKey = core.TrunkKey{Consumer: agency, ID: "main"}

func target(gen uint64, expires time.Duration) trunks.Target {
	return trunks.Target{
		Key: mainKey, Host: "sip.carrier.test", Port: 5060,
		Register:   trunks.Register{Enabled: true, Expires: expires},
		Generation: gen,
	}
}

type rig struct {
	clock  *fakeClock
	reg    *fakeRegistry
	sender *fakeSender
	fails  *failures
	mgr    *Manager
	cancel context.CancelFunc
	done   chan struct{}
}

func newRig(t *testing.T, mod func(*Config)) *rig {
	t.Helper()
	r := &rig{clock: newFakeClock(), reg: newFakeRegistry(), sender: &fakeSender{}, fails: &failures{}}
	cfg := Config{
		Registry:       r.reg,
		Sender:         r.sender,
		Clock:          r.clock,
		Rand:           func() float64 { return 0 },
		ResyncInterval: time.Hour,
		OnFailure:      r.fails.record,
		Logger:         testLogger(),
	}
	if mod != nil {
		mod(&cfg)
	}
	mgr, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.mgr = mgr
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel, r.done = cancel, make(chan struct{})
	go func() {
		defer close(r.done)
		mgr.Run(ctx)
	}()
	t.Cleanup(r.stop)
	return r
}

func (r *rig) stop() {
	r.cancel()
	<-r.done
}

func (r *rig) waitSends(t *testing.T, n int) {
	t.Helper()
	waitFor(t, "REGISTER requests", func() bool { return r.sender.count() >= n })
}

func (r *rig) waitWaiter(t *testing.T, d time.Duration) {
	t.Helper()
	waitFor(t, "a timer at +"+d.String(), func() bool { return r.clock.hasWaiterAt(d) })
}

func (r *rig) waitState(t *testing.T, want trunks.RegistrationState) trunks.Registration {
	t.Helper()
	var st trunks.Registration
	waitFor(t, "registration state "+string(want), func() bool {
		st = r.reg.state(mainKey)
		return st.State == want
	})
	return st
}

func TestNewRequiresRegistryAndSender(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("empty config accepted")
	}
}

func TestRegisterAndRefresh(t *testing.T) {
	r := newRig(t, nil)
	r.reg.put(target(1, 300*time.Second))
	r.mgr.Kick()
	r.waitSends(t, 1)
	st := r.waitState(t, trunks.RegistrationRegistered)
	if !st.ExpiresAt.Equal(t0.Add(300*time.Second)) || st.LastSIPStatus != 200 || st.Failures != 0 {
		t.Fatalf("state %+v", st)
	}
	r.waitWaiter(t, 150*time.Second)
	r.clock.Advance(149 * time.Second)
	if r.sender.count() != 1 {
		t.Fatal("refreshed early")
	}
	r.clock.Advance(time.Second)
	r.waitSends(t, 2)
	reqs := r.sender.requests()
	if reqs[0].callID != reqs[1].callID || reqs[1].expires != 300*time.Second {
		t.Fatalf("refresh %+v after %+v", reqs[1], reqs[0])
	}
	waitFor(t, "new expiry", func() bool {
		return r.reg.state(mainKey).ExpiresAt.Equal(t0.Add(450 * time.Second))
	})
}

func TestGrantedShorterThanAsked(t *testing.T) {
	r := newRig(t, nil)
	r.sender.push(Result{Status: 200, Granted: 50 * time.Second})
	r.reg.put(target(1, 3600*time.Second))
	r.mgr.Kick()
	st := r.waitState(t, trunks.RegistrationRegistered)
	if !st.ExpiresAt.Equal(t0.Add(50 * time.Second)) {
		t.Fatalf("expires_at %v", st.ExpiresAt)
	}
	r.waitWaiter(t, 20*time.Second) // granted − 30 s
}

// A 200 that grants expires=0 (RFC 3261 §10.2.4: the binding was removed)
// is not a registration: the trunk is not registered and the REGISTER is
// retried with back-off.
func TestZeroGrantIsNotRegistered(t *testing.T) {
	r := newRig(t, nil)
	r.sender.push(Result{Status: 200})
	r.reg.put(target(1, 300*time.Second))
	r.mgr.Kick()
	st := r.waitState(t, trunks.RegistrationFailed)
	if st.LastSIPStatus != 200 || st.Failures != 1 || !st.ExpiresAt.IsZero() || st.LastError == "" {
		t.Fatalf("after expires=0: %+v", st)
	}
	if n := r.fails.get(FailureRejected); n != 1 {
		t.Fatalf("failures{rejected} = %d, want 1", n)
	}
	r.waitWaiter(t, DefaultBackoffBase)
	r.clock.Advance(DefaultBackoffBase)
	r.waitSends(t, 2)
	if st := r.waitState(t, trunks.RegistrationRegistered); st.Failures != 0 {
		t.Fatalf("after retry: %+v", st)
	}
}

func TestIntervalTooBrief(t *testing.T) {
	r := newRig(t, nil)
	r.sender.push(Result{Status: 423, MinExpires: 600 * time.Second})
	r.reg.put(target(1, 300*time.Second))
	r.mgr.Kick()
	r.waitSends(t, 2)
	r.waitState(t, trunks.RegistrationRegistered)
	reqs := r.sender.requests()
	if reqs[0].expires != 300*time.Second || reqs[1].expires != 600*time.Second {
		t.Fatalf("expires %v then %v", reqs[0].expires, reqs[1].expires)
	}
	if n := r.fails.get(FailureRejected); n != 0 {
		t.Fatalf("423 counted as failure %d times", n)
	}
	r.waitWaiter(t, 300*time.Second) // refresh keeps the longer expiry
}

func TestRepeated423IsAFailure(t *testing.T) {
	r := newRig(t, nil)
	// A registrar whose Min-Expires is not above what we asked for.
	r.sender.push(Result{Status: 423, MinExpires: 60 * time.Second})
	r.reg.put(target(1, 300*time.Second))
	r.mgr.Kick()
	st := r.waitState(t, trunks.RegistrationFailed)
	if st.LastSIPStatus != 423 || r.fails.get(FailureRejected) != 1 {
		t.Fatalf("state %+v", st)
	}
}

func TestBackoffAndRetryAfter(t *testing.T) {
	r := newRig(t, nil)
	r.sender.push(
		Result{Status: 503, RetryAfter: 42 * time.Second},
		Result{Timeout: true, Err: errors.New("no response")},
		Result{Err: errors.New("connection refused")},
	)
	r.reg.put(target(1, 300*time.Second))
	r.mgr.Kick()
	st := r.waitState(t, trunks.RegistrationFailed)
	if st.LastSIPStatus != 503 || st.Failures != 1 || st.LastError == "" {
		t.Fatalf("after 503: %+v", st)
	}
	r.waitWaiter(t, 42*time.Second) // Retry-After wins
	r.clock.Advance(42 * time.Second)
	r.waitSends(t, 2)
	r.waitWaiter(t, 10*time.Second) // second failure: 5 s doubled
	r.clock.Advance(10 * time.Second)
	r.waitSends(t, 3)
	r.waitWaiter(t, 20*time.Second)
	if st := r.reg.state(mainKey); st.Failures != 3 || st.LastError != "connection refused" {
		t.Fatalf("after 3 failures: %+v", st)
	}
	r.clock.Advance(20 * time.Second)
	st = r.waitState(t, trunks.RegistrationRegistered)
	if st.Failures != 0 || st.LastError != "" {
		t.Fatalf("success did not reset: %+v", st)
	}
	for reason, n := range map[FailureReason]int{FailureRejected: 1, FailureTimeout: 1, FailureError: 1, FailureAuth: 0} {
		if got := r.fails.get(reason); got != n {
			t.Errorf("failures{%s} = %d, want %d", reason, got, n)
		}
	}
}

func TestAuthFailureRetriesSlowly(t *testing.T) {
	r := newRig(t, nil)
	r.sender.push(Result{Status: 403, AuthFailed: true, Err: errors.New("credentials refused (403)")})
	r.reg.put(target(1, 300*time.Second))
	r.mgr.Kick()
	st := r.waitState(t, trunks.RegistrationFailed)
	if r.fails.get(FailureAuth) != 1 || st.LastSIPStatus != 403 {
		t.Fatalf("state %+v", st)
	}
	r.waitWaiter(t, DefaultAuthRetry)
	r.clock.Advance(DefaultAuthRetry - time.Second)
	time.Sleep(10 * time.Millisecond)
	if r.sender.count() != 1 {
		t.Fatal("retried before AuthRetry")
	}
	r.clock.Advance(time.Second)
	r.waitSends(t, 2)
	r.waitState(t, trunks.RegistrationRegistered)
}

func TestBindingExpiresWhileRefreshFails(t *testing.T) {
	r := newRig(t, func(c *Config) { c.BackoffBase = 200 * time.Second })
	r.reg.put(target(1, 300*time.Second))
	r.mgr.Kick()
	r.waitState(t, trunks.RegistrationRegistered)
	r.sender.push(Result{Status: 500})
	r.waitWaiter(t, 150*time.Second)
	r.clock.Advance(150 * time.Second)
	r.waitSends(t, 2)
	// The binding is still valid until t0+300 s: still registered.
	waitFor(t, "failed refresh recorded", func() bool { return r.reg.state(mainKey).LastSIPStatus == 500 })
	if st := r.reg.state(mainKey); st.State != trunks.RegistrationRegistered || st.Failures != 1 {
		t.Fatalf("after failed refresh: %+v", st)
	}
	r.waitWaiter(t, 150*time.Second) // the expiry comes before the retry at +200 s
	r.clock.Advance(150 * time.Second)
	st := r.waitState(t, trunks.RegistrationFailed)
	if !st.ExpiresAt.IsZero() || r.sender.count() != 2 {
		t.Fatalf("at expiry: %+v, %d sends", st, r.sender.count())
	}
	r.waitWaiter(t, 50*time.Second)
	r.clock.Advance(50 * time.Second)
	r.waitSends(t, 3)
	r.waitState(t, trunks.RegistrationRegistered)
}

func TestDeleteUnregisters(t *testing.T) {
	r := newRig(t, nil)
	r.reg.put(target(1, 300*time.Second))
	r.mgr.Kick()
	r.waitState(t, trunks.RegistrationRegistered)
	r.reg.remove(mainKey)
	r.mgr.Kick()
	r.waitSends(t, 2)
	if last := r.sender.requests()[1]; last.expires != 0 {
		t.Fatalf("delete sent expires %v", last.expires)
	}
	waitFor(t, "loop stopped", func() bool { return len(r.mgr.Running()) == 0 })
}

func TestReplaceUnregistersBeforeNewGeneration(t *testing.T) {
	r := newRig(t, nil)
	r.reg.put(target(1, 300*time.Second))
	r.mgr.Kick()
	r.waitState(t, trunks.RegistrationRegistered)
	r.reg.put(target(2, 600*time.Second))
	r.mgr.Kick()
	r.waitSends(t, 3)
	reqs := r.sender.requests()
	if reqs[1].gen != 1 || reqs[1].expires != 0 || reqs[2].gen != 2 || reqs[2].expires != 600*time.Second {
		t.Fatalf("requests %+v", reqs)
	}
	if reqs[2].callID == reqs[0].callID {
		t.Fatal("new generation reused the Call-ID")
	}
}

func TestNeverRegisteredNoUnregister(t *testing.T) {
	r := newRig(t, nil)
	r.sender.push(Result{Status: 503})
	r.reg.put(target(1, 300*time.Second))
	r.mgr.Kick()
	r.waitState(t, trunks.RegistrationFailed)
	r.reg.remove(mainKey)
	r.mgr.Kick()
	waitFor(t, "loop stopped", func() bool { return len(r.mgr.Running()) == 0 })
	r.stop()
	if n := r.sender.count(); n != 1 {
		t.Fatalf("%d requests, want 1", n)
	}
}

func TestShutdownUnregisters(t *testing.T) {
	r := newRig(t, nil)
	r.reg.put(target(1, 300*time.Second))
	r.mgr.Kick()
	r.waitState(t, trunks.RegistrationRegistered)
	r.stop()
	reqs := r.sender.requests()
	if len(reqs) != 2 || reqs[1].expires != 0 {
		t.Fatalf("requests %+v", reqs)
	}
}

func TestResyncWithoutKickAndDisabledTrunks(t *testing.T) {
	r := newRig(t, func(c *Config) { c.ResyncInterval = 30 * time.Second })
	off := target(1, 300*time.Second)
	off.Key = core.TrunkKey{Consumer: agency, ID: "plain"}
	off.Register.Enabled = false
	r.reg.put(off)
	r.waitWaiter(t, 30*time.Second)
	r.reg.put(target(1, 300*time.Second)) // no Kick
	r.clock.Advance(30 * time.Second)
	r.waitState(t, trunks.RegistrationRegistered)
	if run := r.mgr.Running(); len(run) != 1 || run[0] != mainKey {
		t.Fatalf("running %v", run)
	}
}

func TestStartSpread(t *testing.T) {
	r := newRig(t, func(c *Config) {
		c.StartSpread = 4 * time.Second
		c.Rand = func() float64 { return 0.5 }
	})
	r.reg.put(target(1, 300*time.Second))
	r.mgr.Kick()
	r.waitWaiter(t, 2*time.Second)
	if r.sender.count() != 0 {
		t.Fatal("sent before the spread delay")
	}
	r.clock.Advance(2 * time.Second)
	r.waitSends(t, 1)
}

// A panic while sending a REGISTER (it parses the registrar's challenge and Expires) is
// contained: the attempt counts as failed, the loop retries and registers (audit DOS-7).
func TestRegisterPanicIsAFailedAttempt(t *testing.T) {
	var n atomic.Int32
	core.SetPanicCounter(func(c string) {
		if c == core.ComponentRegister {
			n.Add(1)
		}
	})
	t.Cleanup(func() { core.SetPanicCounter(nil) })
	r := newRig(t, nil)
	r.sender.mu.Lock()
	r.sender.panics = 1
	r.sender.mu.Unlock()
	r.reg.put(target(1, 300*time.Second))
	r.mgr.Kick()
	r.waitSends(t, 1)
	deadline := time.Now().Add(3 * time.Second)
	for r.sender.count() < 2 && time.Now().Before(deadline) {
		r.clock.Advance(time.Minute) // past the retry delay
		time.Sleep(time.Millisecond)
	}
	r.waitState(t, trunks.RegistrationRegistered)
	if n.Load() != 1 {
		t.Fatalf("%d register panics counted, want 1", n.Load())
	}
}
