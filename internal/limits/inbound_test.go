package limits

import (
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
)

// newInboundLimiter is newLimiter with the inbound admission caps of the configuration's
// defaults (ADR 0038): 10 calls a second per trunk, 20 unconfirmed per trunk, 50 per
// consumer.
func newInboundLimiter(t *testing.T, global int, q map[core.ConsumerID]ConsumerQuota) (*Limiter, *fakeClock) {
	t.Helper()
	clk := newFakeClock()
	l, err := New(Config{GlobalChannels: global, Consumers: q, Clock: clk,
		InboundTrunkCPS: 10, InboundUnconfirmedTrunk: 20, InboundUnconfirmedConsumer: 50})
	if err != nil {
		t.Fatal(err)
	}
	return l, clk
}

// Inbound INVITEs take a token from the trunk's inbound call-rate bucket (audit VOIP-3,
// ADR 0038): here 10 per second per trunk, refused at once (no wait) above it. A
// spoofed flood on one trunk cannot take channels faster than that.
func TestInboundTrunkCPS(t *testing.T) {
	l, clk := newInboundLimiter(t, 100, map[core.ConsumerID]ConsumerQuota{agency: {0, 100, 5}})
	tr := trunk(agency, "t", 0, 0)
	other := trunk(agency, "other", 0, 0)
	ok := 0
	var last error
	for range 30 {
		if _, err := l.AcquireInbound(agency, tr); err == nil {
			ok++
		} else {
			last = err
		}
	}
	if ok != 10 || limitOf(last) != Limit("inbound_trunk_cps") {
		t.Fatalf("%d admitted in one instant, last refusal %v; want 10 then inbound_trunk_cps", ok, last)
	}
	if _, err := l.AcquireInbound(agency, other); err != nil {
		t.Fatalf("another trunk's inbound refused: %v", err)
	}
	clk.Advance(time.Second)
	if _, err := l.AcquireInbound(agency, tr); err != nil {
		t.Fatalf("after a second: %v", err)
	}
}

// Inbound calls that are not yet confirmed (offered, or answered but not ACKed) are capped
// per trunk (here 20) and per consumer (here 50), so INVITEs from a spoofed source
// that never ACKs cannot hold more channels than that (audit VOIP-3, ADR 0038).
func TestInboundUnconfirmedCaps(t *testing.T) {
	l, clk := newInboundLimiter(t, 200, map[core.ConsumerID]ConsumerQuota{agency: {0, 200, 5}, voice: {0, 200, 5}})
	acquire := func(c core.ConsumerID, tr Trunk) error {
		clk.Advance(200 * time.Millisecond) // stay inside the call rate
		_, err := l.AcquireInbound(c, tr)
		return err
	}
	t1 := trunk(agency, "t1", 0, 0)
	for i := range 20 {
		if err := acquire(agency, t1); err != nil {
			t.Fatalf("unconfirmed call %d refused: %v", i+1, err)
		}
	}
	if err := acquire(agency, t1); limitOf(err) != Limit("inbound_unconfirmed_trunk") {
		t.Fatalf("21st unconfirmed call on one trunk: %v, want inbound_unconfirmed_trunk", err)
	}
	for _, id := range []string{"t2", "t3"} {
		for range 20 {
			_ = acquire(agency, trunk(agency, id, 0, 0))
		}
	}
	if got := l.ConsumerActive(agency); got != 50 {
		t.Fatalf("agency holds %d unconfirmed calls over three trunks, want the consumer cap 50", got)
	}
	if err := acquire(voice, trunk(voice, "t1", 0, 0)); err != nil {
		t.Fatalf("the other consumer's inbound call refused: %v", err)
	}
}

// Confirm (the caller's ACK) frees the unconfirmed slot but keeps the channel; Release
// frees both, once, whether or not the call was confirmed. Disabled caps admit freely.
func TestInboundConfirm(t *testing.T) {
	l, err := New(Config{GlobalChannels: 10, Consumers: map[core.ConsumerID]ConsumerQuota{agency: {0, 10, 5}},
		Clock: newFakeClock(), InboundTrunkCPS: 100, InboundUnconfirmedTrunk: 2})
	if err != nil {
		t.Fatal(err)
	}
	tr := trunk(agency, "t", 0, 0)
	a, _ := l.AcquireInbound(agency, tr)
	b, _ := l.AcquireInbound(agency, tr)
	if _, err := l.AcquireInbound(agency, tr); limitOf(err) != LimitInboundUnconfirmedTrunk {
		t.Fatalf("third unconfirmed: %v", err)
	}
	a.Confirm()
	a.Confirm()
	if l.UnconfirmedInbound(agency) != 1 || l.Active() != 2 {
		t.Fatalf("after Confirm: unconfirmed %d, active %d", l.UnconfirmedInbound(agency), l.Active())
	}
	c, err := l.AcquireInbound(agency, tr)
	if err != nil {
		t.Fatalf("after Confirm: %v", err)
	}
	a.Release()
	b.Release()
	b.Confirm() // after Release: nothing
	c.Release()
	c.Release()
	if l.UnconfirmedInbound(agency) != 0 || l.Active() != 0 || l.TrunkActive(tr.Key) != 0 {
		t.Fatalf("not back to zero: unconfirmed %d, active %d", l.UnconfirmedInbound(agency), l.Active())
	}
	o, err := l.AcquireOutbound(t.Context(), agency, tr)
	if err != nil {
		t.Fatal(err)
	}
	if l.UnconfirmedInbound(agency) != 0 {
		t.Fatal("an outbound call counted as unconfirmed inbound")
	}
	o.Release()

	off, err := New(Config{GlobalChannels: 100, Consumers: map[core.ConsumerID]ConsumerQuota{agency: {0, 100, 5}},
		Clock: newFakeClock()}) // 0: no inbound caps
	if err != nil {
		t.Fatal(err)
	}
	for i := range 100 {
		if _, err := off.AcquireInbound(agency, tr); err != nil {
			t.Fatalf("caps off: call %d refused: %v", i+1, err)
		}
	}
}
