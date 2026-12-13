package register

import (
	"context"
	"io"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/trunks"
)

func TestMain(m *testing.M) {
	sip.SetLibraryLogger(testLogger())
	os.Exit(m.Run())
}

// testLogger discards logs unless REGISTER_TEST_LOG is set.
func testLogger() *slog.Logger {
	w := io.Discard
	if os.Getenv("REGISTER_TEST_LOG") != "" {
		w = os.Stderr
	}
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

const agency core.ConsumerID = "agency"

var t0 = time.Date(2026, 12, 8, 10, 14, 0, 0, time.UTC)

// fakeClock is a manual clock: After registers a waiter fired by Advance.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []clockWaiter
}

type clockWaiter struct {
	at time.Time
	ch chan time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{now: t0} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	if d <= 0 {
		ch <- c.now
		return ch
	}
	c.waiters = append(c.waiters, clockWaiter{at: c.now.Add(d), ch: ch})
	return ch
}

// Advance moves the clock and fires the waiters that are due.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	kept := c.waiters[:0]
	for _, w := range c.waiters {
		if !w.at.After(c.now) {
			w.ch <- c.now
			continue
		}
		kept = append(kept, w)
	}
	c.waiters = kept
}

// hasWaiterAt reports whether someone waits for exactly now+d.
func (c *fakeClock) hasWaiterAt(d time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	at := c.now.Add(d)
	for _, w := range c.waiters {
		if w.at.Equal(at) {
			return true
		}
	}
	return false
}

// waitFor polls cond for up to 3 s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// fakeRegistry holds targets and records SetRegistration.
type fakeRegistry struct {
	mu      sync.Mutex
	targets map[core.TrunkKey]trunks.Target
	reg     map[core.TrunkKey]trunks.Registration
	history []trunks.Registration
}

func newFakeRegistry() *fakeRegistry {
	return &fakeRegistry{targets: map[core.TrunkKey]trunks.Target{}, reg: map[core.TrunkKey]trunks.Registration{}}
}

func (r *fakeRegistry) put(t trunks.Target) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.targets[t.Key] = t
}

func (r *fakeRegistry) remove(k core.TrunkKey) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.targets, k)
}

func (r *fakeRegistry) All() []trunks.Trunk {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []trunks.Trunk
	for k, t := range r.targets {
		out = append(out, trunks.Trunk{Consumer: k.Consumer, ID: k.ID, Register: trunks.RegisterView{Enabled: t.Register.Enabled}})
	}
	return out
}

func (r *fakeRegistry) Target(k core.TrunkKey) (trunks.Target, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.targets[k]
	return t, ok
}

func (r *fakeRegistry) SetRegistration(k core.TrunkKey, gen uint64, st trunks.Registration) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t, ok := r.targets[k]; !ok || t.Generation != gen {
		return false
	}
	r.reg[k] = st
	r.history = append(r.history, st)
	return true
}

func (r *fakeRegistry) state(k core.TrunkKey) trunks.Registration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reg[k]
}

// fakeSender returns scripted results (200 granting the requested expiry
// when the script is empty) and records every request.
type fakeSender struct {
	mu     sync.Mutex
	script []Result
	sent   []sentReq
	panics int // the next panics sends panic (audit DOS-7)
}

type sentReq struct {
	gen     uint64
	callID  string
	expires time.Duration
}

func (s *fakeSender) push(r ...Result) {
	s.mu.Lock()
	s.script = append(s.script, r...)
	s.mu.Unlock()
}

func (s *fakeSender) Send(_ context.Context, b *Binding, expires time.Duration) Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	b.CSeq++
	s.sent = append(s.sent, sentReq{gen: b.Target.Generation, callID: b.CallID, expires: expires})
	if s.panics > 0 {
		s.panics--
		panic("injected REGISTER panic")
	}
	if len(s.script) == 0 || expires == 0 {
		return Result{Status: 200, Granted: expires}
	}
	r := s.script[0]
	s.script = s.script[1:]
	return r
}

func (s *fakeSender) requests() []sentReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]sentReq(nil), s.sent...)
}

func (s *fakeSender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sent)
}

// failures records OnFailure.
type failures struct {
	mu sync.Mutex
	n  map[FailureReason]int
}

func (f *failures) record(_ core.TrunkKey, r FailureReason) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.n == nil {
		f.n = map[FailureReason]int{}
	}
	f.n[r]++
}

func (f *failures) get(r FailureReason) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n[r]
}
