package trunks

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sip"
)

func TestMain(m *testing.M) {
	// sipgo's package-level logger is global: set it once, before any stack.
	sip.SetLibraryLogger(testLogger())
	os.Exit(m.Run())
}

// testLogger discards logs unless TRUNKS_TEST_LOG is set.
func testLogger() *slog.Logger {
	w := io.Discard
	if os.Getenv("TRUNKS_TEST_LOG") != "" {
		w = os.Stderr
	}
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

const (
	agency    core.ConsumerID = "agency"
	voiceCore core.ConsumerID = "voice-core"
)

var (
	pubA  = netip.MustParseAddr("45.10.20.30")
	pubB  = netip.MustParseAddr("45.10.20.31")
	pubC  = netip.MustParseAddr("81.2.69.160")
	ownIP = netip.MustParseAddr("52.1.2.3")
)

// fakeResolver answers from a map; unknown names are NXDOMAIN.
type fakeResolver struct {
	mu    sync.Mutex
	hosts map[string][]netip.Addr
	calls int
}

func newResolver(kv ...any) *fakeResolver {
	r := &fakeResolver{hosts: map[string][]netip.Addr{}}
	for i := 0; i < len(kv); i += 2 {
		r.hosts[kv[i].(string)] = kv[i+1].([]netip.Addr)
	}
	return r
}

func (r *fakeResolver) set(host string, addrs ...netip.Addr) {
	r.mu.Lock()
	r.hosts[host] = addrs
	r.mu.Unlock()
}

func (r *fakeResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	a, ok := r.hosts[host]
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	return slices.Clone(a), nil
}

// fakeSources records every allowlist pushed to the source filter.
type fakeSources struct {
	mu      sync.Mutex
	updates [][]netip.Prefix
}

func (f *fakeSources) Update(p []netip.Prefix) {
	f.mu.Lock()
	f.updates = append(f.updates, slices.Clone(p))
	f.mu.Unlock()
}

func (f *fakeSources) last() []netip.Prefix {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.updates) == 0 {
		return nil
	}
	return f.updates[len(f.updates)-1]
}

func (f *fakeSources) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.updates)
}

// fakeDIDs reports a fixed count per trunk key.
type fakeDIDs map[core.TrunkKey]int

func (d fakeDIDs) DIDCount(c core.ConsumerID, id string) int {
	return d[core.TrunkKey{Consumer: c, ID: id}]
}

// fakeClock is a manual clock. After registers a waiter fired by Advance.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []clockWaiter
}

type clockWaiter struct {
	at time.Time
	ch chan time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 8, 10, 14, 0, 0, time.UTC)}
}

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

func (c *fakeClock) pending() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.waiters)
}

// fakeProber returns scripted outcomes, or blocks on gate when set.
type fakeProber struct {
	mu       sync.Mutex
	outcomes []Outcome // consumed in order; when empty, ok
	calls    []probeCall
	gate     chan struct{}
	panics   int // the next panics probes panic (audit DOS-7)
}

type probeCall struct {
	target Target
	kind   ProbeKind
}

func (p *fakeProber) script(o ...Outcome) {
	p.mu.Lock()
	p.outcomes = append(p.outcomes, o...)
	p.mu.Unlock()
}

func (p *fakeProber) Probe(ctx context.Context, t Target, kind ProbeKind) Outcome {
	p.mu.Lock()
	p.calls = append(p.calls, probeCall{t, kind})
	if p.panics > 0 {
		p.panics--
		p.mu.Unlock()
		panic("injected probe panic")
	}
	gate := p.gate
	o := Outcome{Result: ResultOK, SIPStatus: 200, RTT: 23 * time.Millisecond}
	if len(p.outcomes) > 0 {
		o, p.outcomes = p.outcomes[0], p.outcomes[1:]
	}
	p.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return Outcome{Result: ResultError, Err: ctx.Err()}
		}
	}
	return o
}

func (p *fakeProber) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

func (p *fakeProber) lastCall() probeCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls[len(p.calls)-1]
}

// waitFor polls cond for up to 2 s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func ptr[T any](v T) *T { return &v }

// validSpec is a minimal valid digest trunk on host "sip.carrier.test".
func validSpec() Spec {
	return Spec{
		Host:      "sip.carrier.test",
		Transport: "udp",
		Auth: AuthSpec{
			Mode:     AuthDigest,
			Username: ptr("acct_1"),
			Password: core.Secret("pw-for-tests"),
		},
		NumberFormat:   "e164_plus",
		CallerIDHeader: "from",
		MaxChannels:    10,
		CPS:            2,
	}
}

// newTestRegistry returns a registry with a public-only guard over res and
// own address ownIP, a fake source updater, no prober and a fake clock.
func newTestRegistry(t *testing.T, res *fakeResolver, mod func(*Config)) (*Registry, *fakeSources) {
	t.Helper()
	src := &fakeSources{}
	cfg := Config{
		Guard:   PublicGuard{Resolver: res, Own: []netip.Addr{ownIP}},
		Sources: src,
		Clock:   newFakeClock(),
		Logger:  testLogger(),
	}
	if mod != nil {
		mod(&cfg)
	}
	r := New(cfg)
	t.Cleanup(r.Close)
	return r, src
}

func mustPut(t *testing.T, r *Registry, c core.ConsumerID, id string, s Spec) Trunk {
	t.Helper()
	tr, _, err := r.Put(context.Background(), c, id, s)
	if err != nil {
		t.Fatalf("Put(%s, %s): %v", c, id, err)
	}
	return tr
}
