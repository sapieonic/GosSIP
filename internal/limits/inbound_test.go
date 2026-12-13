package limits

import (
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
)

// Inbound INVITEs take a token from the trunk's inbound call-rate bucket (audit VOIP-3,
// ADR 0038): by default 10 per second per trunk, refused at once (no wait) above it. A
// spoofed flood on one trunk cannot take channels faster than that.
func TestInboundTrunkCPS(t *testing.T) {
	l, clk := newLimiter(t, 100, map[core.ConsumerID]ConsumerQuota{agency: {0, 100, 5}})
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
// per trunk (default 20) and per consumer (default 50), so INVITEs from a spoofed source
// that never ACKs cannot hold more channels than that (audit VOIP-3, ADR 0038).
func TestInboundUnconfirmedCaps(t *testing.T) {
	l, clk := newLimiter(t, 200, map[core.ConsumerID]ConsumerQuota{agency: {0, 200, 5}, voice: {0, 200, 5}})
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
