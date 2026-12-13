package limits

import (
	"context"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
)

// model is the reference channel model the Limiter must match: a consumer may hold up to
// its maximum; below its reservation a channel always comes from the reservation; above
// it, from the shared pool (global − Σ reserved); a trunk holds at most its ceiling.
type model struct {
	global   int
	quotas   map[core.ConsumerID]ConsumerQuota
	active   map[core.ConsumerID]int
	trunkMax map[core.TrunkKey]int
	trunkAct map[core.TrunkKey]int
}

func (m *model) shared() (used, capacity int) {
	reserved := 0
	for c, q := range m.quotas {
		reserved += q.Reserved
		used += max(0, m.active[c]-q.Reserved)
	}
	return used, m.global - reserved
}

// admits says whether the model admits a call, and which limit refuses it otherwise.
func (m *model) admits(c core.ConsumerID, k core.TrunkKey) (bool, Limit) {
	q := m.quotas[c]
	if m.active[c] >= q.Max {
		return false, LimitConsumerChannels
	}
	if mx := m.trunkMax[k]; mx > 0 && m.trunkAct[k] >= mx {
		return false, LimitTrunkChannels
	}
	used, capacity := m.shared()
	if m.active[c] >= q.Reserved && used >= capacity {
		return false, LimitGlobalChannels
	}
	return true, ""
}

// TestChannelModelProperty drives random acquire/release sequences over random quotas and
// checks after every step that the Limiter agrees with the reference model exactly: it
// admits every call the model admits (no spurious refusal), refuses with the model's
// limit otherwise, and its counters never break an invariant (global, per consumer, per
// trunk, reservations kept for their owner).
func TestChannelModelProperty(t *testing.T) {
	for seed := range uint64(150) {
		rng := rand.New(rand.NewPCG(seed, 0x9e3779b97f4a7c15))
		global := 1 + rng.IntN(12)
		consumers := []core.ConsumerID{"agency", "voice-core", "third"}
		quotas := map[core.ConsumerID]ConsumerQuota{}
		left := global
		for _, c := range consumers {
			res := 0
			if left > 0 {
				res = rng.IntN(min(left, 3) + 1)
			}
			left -= res
			mx := max(res, 1) + rng.IntN(global-max(res, 1)+1)
			quotas[c] = ConsumerQuota{Reserved: res, Max: mx}
		}
		lim, err := New(Config{GlobalChannels: global, Consumers: quotas, Clock: newFakeClock(),
			InboundTrunkCPS: -1, InboundUnconfirmedTrunk: -1, InboundUnconfirmedConsumer: -1}) // channel model only (ADR 0038 caps: inbound_test.go)
		if err != nil {
			t.Fatalf("seed %d: %v (%+v)", seed, err, quotas)
		}
		m := &model{global: global, quotas: quotas, active: map[core.ConsumerID]int{},
			trunkMax: map[core.TrunkKey]int{}, trunkAct: map[core.TrunkKey]int{}}
		type held struct {
			l Lease
			c core.ConsumerID
			k core.TrunkKey
		}
		var leases []held
		for step := range 200 {
			where := fmt.Sprintf("seed %d step %d", seed, step)
			if len(leases) > 0 && rng.IntN(3) == 0 {
				i := rng.IntN(len(leases))
				h := leases[i]
				leases = append(leases[:i], leases[i+1:]...)
				h.l.Release()
				if rng.IntN(4) == 0 {
					h.l.Release() // idempotent
				}
				m.active[h.c]--
				m.trunkAct[h.k]--
			} else {
				c := consumers[rng.IntN(len(consumers))]
				k := core.TrunkKey{Consumer: c, ID: fmt.Sprintf("t%d", rng.IntN(2))}
				if _, ok := m.trunkMax[k]; !ok {
					m.trunkMax[k] = rng.IntN(4) // 0: no ceiling
				}
				tr := Trunk{Key: k, MaxChannels: m.trunkMax[k]}
				ok, want := m.admits(c, k)
				var l Lease
				if rng.IntN(2) == 0 {
					l, err = lim.AcquireInbound(c, tr)
				} else {
					l, err = lim.AcquireOutbound(context.Background(), c, tr)
				}
				switch {
				case ok && err != nil:
					t.Fatalf("%s: %s refused (%v) though the model admits it; model %+v", where, c, err, m.active)
				case !ok && err == nil:
					t.Fatalf("%s: %s admitted though the model refuses (%s); model %+v", where, c, want, m.active)
				case !ok && limitOf(err) != want:
					t.Fatalf("%s: refused with %s, model says %s", where, limitOf(err), want)
				case ok:
					leases = append(leases, held{l, c, k})
					m.active[c]++
					m.trunkAct[k]++
				}
			}
			total := 0
			for _, c := range consumers {
				if got := lim.ConsumerActive(c); got != m.active[c] || got > quotas[c].Max || got < 0 {
					t.Fatalf("%s: %s active %d, model %d, max %d", where, c, got, m.active[c], quotas[c].Max)
				}
				total += m.active[c]
			}
			if lim.Active() != total || total > global {
				t.Fatalf("%s: active %d, model %d, global %d", where, lim.Active(), total, global)
			}
			for k, n := range m.trunkAct {
				if got := lim.TrunkActive(k); got != n {
					t.Fatalf("%s: trunk %v active %d, model %d", where, k, got, n)
				}
			}
			// Reservations are kept: every consumer below its reservation can still get a
			// channel from the edge (only its own maximum or a trunk ceiling can refuse).
			used, capacity := m.shared()
			if used > capacity {
				t.Fatalf("%s: shared pool over capacity %d/%d", where, used, capacity)
			}
			if total+sumUnusedReservations(m) > global {
				t.Fatalf("%s: reservations not covered: active %d + unused reserved %d > %d", where, total, sumUnusedReservations(m), global)
			}
		}
		for _, h := range leases {
			h.l.Release()
		}
		if lim.Active() != 0 {
			t.Fatalf("seed %d: %d channels after releasing everything", seed, lim.Active())
		}
	}
}

func sumUnusedReservations(m *model) int {
	n := 0
	for c, q := range m.quotas {
		n += max(0, q.Reserved-m.active[c])
	}
	return n
}

// TestBucketWaitIsExact: for random rates and consumption patterns, the wait the bucket
// reports is exactly enough: a token is there at now+wait, and not earlier than the
// rounding tolerance allows, so a CPS waiter neither spins nor sleeps late.
func TestBucketWaitIsExact(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rng := rand.New(rand.NewPCG(7, 11))
	rates := []float64{0.2, 0.5, 1, 1.5, 3, 7, 10, 33.3, 100, 500}
	for range 2000 {
		rate := rates[rng.IntN(len(rates))]
		b := newBucket(rate, t0)
		now := t0
		for range 1 + rng.IntN(20) {
			now = now.Add(time.Duration(rng.IntN(int(2*time.Second/time.Millisecond))) * time.Millisecond / 10)
			if b.wait(now) == 0 {
				b.take()
			}
		}
		d := b.wait(now)
		if d == 0 {
			continue
		}
		probe := b
		if got := probe.wait(now.Add(d)); got != 0 {
			t.Fatalf("rate %v: token not there after the reported wait %s (still %s)", rate, d, got)
		}
		// The epsilon tolerance (1e-9 tokens) makes a token count epsilon/rate early.
		slack := time.Duration(epsilon/rate*float64(time.Second)) + 2
		probe = b
		if d > slack && probe.wait(now.Add(d-slack)) == 0 {
			t.Fatalf("rate %v: token already there %s before the reported wait %s", rate, slack, d)
		}
		if max := time.Duration(float64(time.Second)/rate) + 1; d > max {
			t.Fatalf("rate %v: wait %s longer than one token interval %s", rate, d, max)
		}
	}
}

// TestCPSAtTheBoundary: with rate r the (burst+1)-th call in the same instant waits
// exactly 1/r for its token when that fits in the CPS wait, and is refused unsent (no
// token taken) when it does not.
func TestCPSAtTheBoundary(t *testing.T) {
	for _, tc := range []struct {
		cps     float64
		maxWait time.Duration
		admit   bool
	}{
		{1, time.Second, true},                    // waits exactly 1 s: admitted
		{1, time.Second - time.Nanosecond, false}, // 1 ns short: refused
		{4, 250 * time.Millisecond, true},         // 4 cps, burst 4: the 5th waits 250 ms
		{0.5, time.Second, false},                 // burst 1, next token in 2 s
		{0.5, 2 * time.Second, true},
	} {
		t.Run(fmt.Sprintf("cps %v wait %s", tc.cps, tc.maxWait), func(t *testing.T) {
			clk := newFakeClock()
			lim, err := New(Config{GlobalChannels: 100, Clock: clk, MaxCPSWait: tc.maxWait,
				Consumers: map[core.ConsumerID]ConsumerQuota{"agency": {Max: 100, CPS: tc.cps}}})
			if err != nil {
				t.Fatal(err)
			}
			tr := Trunk{Key: core.TrunkKey{Consumer: "agency", ID: "t"}}
			burst := int(max(1, tc.cps))
			for i := range burst {
				if _, err := lim.AcquireOutbound(context.Background(), "agency", tr); err != nil {
					t.Fatalf("call %d of the burst: %v", i, err)
				}
			}
			start := clk.Now()
			errc := make(chan error, 1)
			go func() {
				_, err := lim.AcquireOutbound(context.Background(), "agency", tr)
				errc <- err
			}()
			if !tc.admit {
				select {
				case err := <-errc:
					if limitOf(err) != LimitConsumerCPS {
						t.Fatalf("refusal %v, want consumer_cps", err)
					}
					if clk.Now() != start {
						t.Error("the refusal waited")
					}
				case <-time.After(5 * time.Second):
					t.Fatal("a call that cannot get a token in time waited")
				}
				if lim.ConsumerActive("agency") != burst {
					t.Error("a refused call holds a channel")
				}
				return
			}
			// It waits for exactly one token interval.
			clk.waitForWaiters(t, 1)
			clk.Advance(time.Duration(float64(time.Second)/tc.cps) - time.Nanosecond)
			select {
			case err := <-errc:
				t.Fatalf("admitted before its token was due: %v", err)
			case <-time.After(20 * time.Millisecond):
			}
			clk.Advance(time.Nanosecond)
			select {
			case err := <-errc:
				if err != nil {
					t.Fatalf("admitted call refused: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("never admitted")
			}
		})
	}
}
