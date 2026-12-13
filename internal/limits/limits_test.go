package limits

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
)

const (
	agency core.ConsumerID = "agency"
	voice  core.ConsumerID = "voice-core"
)

func trunk(c core.ConsumerID, id string, maxCh int, cps float64) Trunk {
	return Trunk{Key: core.TrunkKey{Consumer: c, ID: id}, MaxChannels: maxCh, CPS: cps}
}

func newLimiter(t *testing.T, global int, q map[core.ConsumerID]ConsumerQuota) (*Limiter, *fakeClock) {
	t.Helper()
	clk := newFakeClock()
	l, err := New(Config{GlobalChannels: global, Consumers: q, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	return l, clk
}

func limitOf(err error) Limit {
	var qe *QuotaError
	var ce *CapacityError
	switch {
	case errors.As(err, &qe):
		return qe.Limit
	case errors.As(err, &ce):
		return ce.Limit
	}
	return ""
}

// acquireNoWait calls AcquireOutbound and expects it to return without the
// fake clock advancing (a CPS refusal must be immediate when the wait would
// exceed the budget).
func acquireNoWait(t *testing.T, l *Limiter, c core.ConsumerID, tr Trunk) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { _, err := l.AcquireOutbound(context.Background(), c, tr); done <- err }()
	select {
	case err := <-done:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("AcquireOutbound waited instead of refusing")
		return nil
	}
}

func TestNewValidation(t *testing.T) {
	tests := []struct {
		name   string
		global int
		q      map[core.ConsumerID]ConsumerQuota
		ok     bool
	}{
		{"valid", 10, map[core.ConsumerID]ConsumerQuota{agency: {3, 6, 1}, voice: {7, 10, 1}}, true},
		{"no consumers", 1, nil, true},
		{"zero global", 0, nil, false},
		{"reservations exceed global", 10, map[core.ConsumerID]ConsumerQuota{agency: {6, 6, 1}, voice: {5, 10, 1}}, false},
		{"reserved above max", 10, map[core.ConsumerID]ConsumerQuota{agency: {5, 4, 1}}, false},
		{"max above global", 10, map[core.ConsumerID]ConsumerQuota{agency: {0, 11, 1}}, false},
		{"max zero", 10, map[core.ConsumerID]ConsumerQuota{agency: {0, 0, 1}}, false},
		{"negative cps", 10, map[core.ConsumerID]ConsumerQuota{agency: {0, 1, -1}}, false},
	}
	for _, tt := range tests {
		_, err := New(Config{GlobalChannels: tt.global, Consumers: tt.q})
		if (err == nil) != tt.ok {
			t.Errorf("%s: err = %v, want ok=%v", tt.name, err, tt.ok)
		}
	}
}

// step is one acquire in a channel-model scenario.
type step struct {
	c       core.ConsumerID
	trunk   string
	inbound bool
	want    Limit // "" = success
}

func TestChannelModel(t *testing.T) {
	// G=10, agency R=3 M=6, voice R=2 M=10 → shared pool 5.
	quotas := map[core.ConsumerID]ConsumerQuota{agency: {3, 6, 1000}, voice: {2, 10, 1000}}
	rep := func(n int, s step) []step {
		out := make([]step, n)
		for i := range out {
			out[i] = s
		}
		return out
	}
	cat := func(parts ...[]step) []step {
		var out []step
		for _, p := range parts {
			out = append(out, p...)
		}
		return out
	}
	tests := []struct {
		name  string
		steps []step
	}{
		{"consumer max", cat(rep(6, step{c: agency}), []step{{c: agency, want: LimitConsumerChannels}})},
		{"consumer max inbound", cat(rep(6, step{c: agency, inbound: true}), []step{{c: agency, inbound: true, want: LimitConsumerChannels}})},
		{"shared pool exhausted by voice, agency keeps reservation", cat(
			rep(7, step{c: voice}), // 2 reserved + 5 shared
			[]step{{c: voice, want: LimitGlobalChannels}},
			rep(3, step{c: agency}), // agency's reservation still free
			[]step{{c: agency, want: LimitGlobalChannels}},
		)},
		{"agency uses shared, voice keeps reservation", cat(
			rep(6, step{c: agency}), // 3 reserved + 3 shared
			rep(4, step{c: voice}),  // 2 reserved + 2 shared → pool full
			[]step{{c: voice, want: LimitGlobalChannels}},
			[]step{{c: agency, want: LimitConsumerChannels}},
		)},
		{"trunk ceiling", cat(
			rep(2, step{c: agency, trunk: "small"}),
			[]step{{c: agency, trunk: "small", want: LimitTrunkChannels}},
			[]step{{c: agency, trunk: "small", inbound: true, want: LimitTrunkChannels}},
			[]step{{c: agency, trunk: "big"}},
		)},
		{"consumer max checked before trunk", cat(
			rep(6, step{c: agency, trunk: "big"}),
			[]step{{c: agency, trunk: "small", want: LimitConsumerChannels}},
		)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l, _ := newLimiter(t, 10, quotas)
			for i, s := range tt.steps {
				tr := trunk(s.c, "big", 100, 0)
				if s.trunk == "small" {
					tr = trunk(s.c, "small", 2, 0)
				}
				var err error
				if s.inbound {
					_, err = l.AcquireInbound(s.c, tr)
				} else {
					_, err = l.AcquireOutbound(context.Background(), s.c, tr)
				}
				if got := limitOf(err); got != s.want || (s.want == "" && err != nil) {
					t.Fatalf("step %d (%+v): err = %v, want limit %q", i, s, err, s.want)
				}
			}
		})
	}
}

func TestErrorTypes(t *testing.T) {
	q := &QuotaError{Limit: LimitConsumerCPS}
	c := &CapacityError{Limit: LimitTrunkCPS}
	if q.Code() != core.ErrQuotaExceeded || c.Code() != core.ErrCapacityExceeded {
		t.Error("codes")
	}
	if q.Error() != "quota exceeded: consumer_cps" || c.Error() != "capacity exceeded: trunk_cps" {
		t.Error("messages")
	}
}

func TestUnknownConsumerAndForeignTrunk(t *testing.T) {
	l, _ := newLimiter(t, 10, map[core.ConsumerID]ConsumerQuota{agency: {0, 5, 1}})
	if _, err := l.AcquireOutbound(context.Background(), voice, trunk(voice, "t", 1, 1)); !errors.Is(err, ErrUnknownConsumer) {
		t.Errorf("unknown consumer: %v", err)
	}
	if _, err := l.AcquireInbound(agency, trunk(voice, "t", 1, 1)); !errors.Is(err, ErrTrunkNotOwned) {
		t.Errorf("foreign trunk: %v", err)
	}
}

func TestLeaseReleaseIdempotent(t *testing.T) {
	l, _ := newLimiter(t, 10, map[core.ConsumerID]ConsumerQuota{agency: {1, 3, 1000}})
	tr := trunk(agency, "t", 5, 0)
	a, err := l.AcquireOutbound(context.Background(), agency, tr)
	if err != nil {
		t.Fatal(err)
	}
	b, err := l.AcquireInbound(agency, tr)
	if err != nil {
		t.Fatal(err)
	}
	if l.Active() != 2 || l.ConsumerActive(agency) != 2 || l.TrunkActive(tr.Key) != 2 {
		t.Fatalf("active = %d/%d/%d", l.Active(), l.ConsumerActive(agency), l.TrunkActive(tr.Key))
	}
	for range 3 {
		a.Release()
	}
	if l.Active() != 1 || l.ConsumerActive(agency) != 1 || l.TrunkActive(tr.Key) != 1 || l.sharedUsed != 0 {
		t.Fatalf("after release: %d/%d/%d shared %d", l.Active(), l.ConsumerActive(agency), l.TrunkActive(tr.Key), l.sharedUsed)
	}
	b.Release()
	b.Release()
	if l.Active() != 0 || l.ConsumerActive(agency) != 0 || l.TrunkActive(tr.Key) != 0 || l.sharedUsed != 0 {
		t.Fatal("not back to zero")
	}
	if l.ConsumerActive("nobody") != 0 || l.TrunkActive(core.TrunkKey{}) != 0 {
		t.Error("unknown keys should report 0")
	}
}

func TestForgetTrunk(t *testing.T) {
	l, _ := newLimiter(t, 10, map[core.ConsumerID]ConsumerQuota{agency: {0, 5, 1000}})
	tr := trunk(agency, "t", 5, 0)
	le, _ := l.AcquireInbound(agency, tr)
	l.ForgetTrunk(tr.Key)
	if _, ok := l.trunks[tr.Key]; !ok {
		t.Fatal("state dropped while a lease is held")
	}
	le.Release()
	if _, ok := l.trunks[tr.Key]; ok {
		t.Fatal("state kept after last release of a forgotten trunk")
	}
	_, _ = l.AcquireInbound(agency, tr)
	l.ForgetTrunk(core.TrunkKey{Consumer: agency, ID: "never"})
	other := trunk(agency, "other", 5, 0)
	le2, _ := l.AcquireInbound(agency, other)
	le2.Release()
	l.ForgetTrunk(other.Key)
	if _, ok := l.trunks[other.Key]; ok {
		t.Fatal("idle trunk not dropped")
	}
}

func TestConsumerCPS(t *testing.T) {
	// agency CPS 2 → burst 2; then one token every 500 ms.
	l, clk := newLimiter(t, 100, map[core.ConsumerID]ConsumerQuota{agency: {0, 100, 2}, voice: {0, 100, 0.5}})
	ctx := context.Background()
	tr := trunk(agency, "t", 0, 0)
	for i := range 2 {
		if _, err := l.AcquireOutbound(ctx, agency, tr); err != nil {
			t.Fatalf("burst %d: %v", i, err)
		}
	}
	// Third call waits 500 ms for a token.
	done := make(chan error, 1)
	go func() { _, err := l.AcquireOutbound(ctx, agency, tr); done <- err }()
	clk.waitForWaiters(t, 1)
	select {
	case err := <-done:
		t.Fatalf("returned before the token: %v", err)
	default:
	}
	clk.Advance(500 * time.Millisecond)
	if err := <-done; err != nil {
		t.Fatalf("after wait: %v", err)
	}

	// voice: CPS 0.5 → burst 1; the second call needs 2 s > 1 s → fails at once.
	vt := trunk(voice, "t", 0, 0)
	if _, err := l.AcquireOutbound(ctx, voice, vt); err != nil {
		t.Fatal(err)
	}
	if err := acquireNoWait(t, l, voice, vt); limitOf(err) != LimitConsumerCPS {
		t.Fatalf("want consumer_cps, got %v", err)
	}
	// Inbound ignores CPS.
	if _, err := l.AcquireInbound(voice, vt); err != nil {
		t.Fatalf("inbound: %v", err)
	}
	clk.Advance(2 * time.Second)
	if _, err := l.AcquireOutbound(ctx, voice, vt); err != nil {
		t.Fatalf("after refill: %v", err)
	}
}

func TestTrunkCPS(t *testing.T) {
	l, clk := newLimiter(t, 100, map[core.ConsumerID]ConsumerQuota{agency: {0, 100, 1000}})
	ctx := context.Background()
	slow := trunk(agency, "slow", 0, 0.5) // burst 1, refill 2 s
	if _, err := l.AcquireOutbound(ctx, agency, slow); err != nil {
		t.Fatal(err)
	}
	if err := acquireNoWait(t, l, agency, slow); limitOf(err) != LimitTrunkCPS {
		t.Fatalf("want trunk_cps, got %v", err)
	}
	// A trunk PUT that raises the rate applies to the next call.
	// Now 1 token needs 250 ms instead of 2 s, within the 1 s budget.
	slow.CPS = 4
	done := make(chan error, 1)
	go func() { _, err := l.AcquireOutbound(ctx, agency, slow); done <- err }()
	clk.waitForWaiters(t, 1)
	clk.Advance(250 * time.Millisecond)
	if err := <-done; err != nil {
		t.Fatalf("after rate change: %v", err)
	}
	// Trunk CPS failure does not consume the consumer's token or a channel.
	if l.ConsumerActive(agency) != 2 {
		t.Fatalf("active = %d", l.ConsumerActive(agency))
	}
}

func TestCPSWaitDeadlineAcrossRetries(t *testing.T) {
	// Two callers race for one token after a 900 ms wait; the loser would need
	// another 900 ms, beyond the 1 s budget, and fails.
	l, clk := newLimiter(t, 100, map[core.ConsumerID]ConsumerQuota{agency: {0, 100, 1.0 / 0.9}})
	ctx := context.Background()
	tr := trunk(agency, "t", 0, 0)
	if _, err := l.AcquireOutbound(ctx, agency, tr); err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 2)
	for range 2 {
		go func() { _, err := l.AcquireOutbound(ctx, agency, tr); errs <- err }()
	}
	clk.waitForWaiters(t, 2)
	clk.Advance(900 * time.Millisecond)
	var ok, quota int
	for range 2 {
		err := <-errs
		switch {
		case err == nil:
			ok++
		case limitOf(err) == LimitConsumerCPS:
			quota++
		default:
			t.Fatalf("unexpected %v", err)
		}
	}
	if ok != 1 || quota != 1 {
		t.Fatalf("ok=%d quota=%d", ok, quota)
	}
}

func TestCPSWaitWokenLateStillGetsToken(t *testing.T) {
	// Found by TestScenarioAggregatorCampaignTCP: a caller that waited for a trunk token and
	// woke a little after its 1 s budget (a busy scheduler) was refused consumer_cps, although
	// both buckets had a token and the consumer's CPS was far from used.
	l, clk := newLimiter(t, 100, map[core.ConsumerID]ConsumerQuota{agency: {0, 100, 1000}})
	ctx := context.Background()
	tr := trunk(agency, "t", 0, 1) // burst 1, one token per second
	if _, err := l.AcquireOutbound(ctx, agency, tr); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := l.AcquireOutbound(ctx, agency, tr); done <- err }()
	clk.waitForWaiters(t, 1)
	clk.Advance(1050 * time.Millisecond) // the timer fires 50 ms past the deadline
	if err := <-done; err != nil {
		t.Fatalf("token available after the wait, got %v", err)
	}
}

func TestCPSWaitRespectsContext(t *testing.T) {
	l, clk := newLimiter(t, 100, map[core.ConsumerID]ConsumerQuota{agency: {0, 100, 2}})
	tr := trunk(agency, "t", 0, 0)
	for range 2 {
		if _, err := l.AcquireOutbound(context.Background(), agency, tr); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := l.AcquireOutbound(ctx, agency, tr); done <- err }()
	clk.waitForWaiters(t, 1)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if l.ConsumerActive(agency) != 2 {
		t.Fatal("cancelled wait took a channel")
	}
	if _, err := l.AcquireOutbound(ctx, agency, tr); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx before acquire: %v", err)
	}
}

// TestConsumerAtMaxNeverBlocksReservation is the property test: whatever
// sequence of acquires and releases happens, a consumer below its
// reservation (and below its maximum) can always take a channel.
func TestConsumerAtMaxNeverBlocksReservation(t *testing.T) {
	ids := []core.ConsumerID{"c-a", "c-b", "c-c", "c-d"}
	for seed := range uint64(50) {
		rng := rand.New(rand.NewPCG(seed, seed*7+1))
		global := 5 + rng.IntN(30)
		quotas := map[core.ConsumerID]ConsumerQuota{}
		left := global
		for _, id := range ids {
			r := rng.IntN(left/2 + 1)
			left -= r
			quotas[id] = ConsumerQuota{Reserved: r, Max: r + rng.IntN(global-r+1), CPS: 0}
			if quotas[id].Max == 0 {
				quotas[id] = ConsumerQuota{Reserved: 0, Max: 1}
			}
		}
		l, err := New(Config{GlobalChannels: global, Consumers: quotas, Clock: newFakeClock(),
			InboundTrunkCPS: -1, InboundUnconfirmedTrunk: -1, InboundUnconfirmedConsumer: -1}) // channel model only (ADR 0038 caps: inbound_test.go)
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		held := map[core.ConsumerID][]Lease{}
		for range 400 {
			id := ids[rng.IntN(len(ids))]
			if rng.IntN(3) == 0 && len(held[id]) > 0 {
				i := rng.IntN(len(held[id]))
				held[id][i].Release()
				held[id] = append(held[id][:i], held[id][i+1:]...)
			} else if le, err := l.AcquireInbound(id, trunk(id, "t", 0, 0)); err == nil {
				held[id] = append(held[id], le)
			}
			total := 0
			for _, c := range ids {
				q := quotas[c]
				n := len(held[c])
				total += n
				if n > q.Max {
					t.Fatalf("seed %d: %s holds %d > max %d", seed, c, n, q.Max)
				}
				if n < q.Reserved {
					le, err := l.AcquireInbound(c, trunk(c, "t", 0, 0))
					if err != nil {
						t.Fatalf("seed %d: %s below reservation (%d < %d) refused: %v", seed, c, n, q.Reserved, err)
					}
					le.Release()
				}
			}
			if total > global || l.Active() != total {
				t.Fatalf("seed %d: total %d, active %d, global %d", seed, total, l.Active(), global)
			}
		}
	}
}

func TestStressRace(t *testing.T) {
	l, err := New(Config{
		GlobalChannels: 20,
		Consumers:      map[core.ConsumerID]ConsumerQuota{agency: {5, 15, 0}, voice: {5, 15, 0}},
		MaxCPSWait:     10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	var inUse [2]atomic.Int32
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			idx := g % 2
			c := []core.ConsumerID{agency, voice}[idx]
			tr := trunk(c, "t", 12, 1e6)
			for i := range 300 {
				var le Lease
				var err error
				if i%2 == 0 {
					le, err = l.AcquireOutbound(context.Background(), c, tr)
				} else {
					le, err = l.AcquireInbound(c, tr)
				}
				if err != nil {
					continue
				}
				if n := inUse[idx].Add(1); n > 12 {
					t.Errorf("%s exceeded its trunk ceiling: %d", c, n)
				}
				inUse[idx].Add(-1)
				le.Release()
				le.Release()
			}
		}()
	}
	wg.Wait()
	if l.Active() != 0 || l.sharedUsed != 0 {
		t.Fatalf("leak: active %d shared %d", l.Active(), l.sharedUsed)
	}
}
