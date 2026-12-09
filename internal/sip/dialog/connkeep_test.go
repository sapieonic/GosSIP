package dialog

import (
	"context"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/netguard"
	"github.com/sapieonic/gossip/internal/sip"
)

const keepIdle = 400 * time.Millisecond

// newIdleEnv is newEnv on a stack with a short TCP idle timeout whose
// ConnInUse hook is bound to the layer once it exists (as internal/app
// does), unless bind is false.
func newIdleEnv(t *testing.T, bind bool) *env {
	t.Helper()
	f := netguard.NewSourceFilter(netguard.Limits{})
	f.Update([]netip.Prefix{netip.PrefixFrom(loopback, 32)})
	var layer atomic.Pointer[Layer]
	s, err := sip.New(sip.Config{
		BindIP: loopback, ExternalIP: extIP, Filter: f, Logger: testLogger(),
		TCPIdleTimeout: keepIdle,
		ConnInUse: func(remote netip.AddrPort) bool {
			l := layer.Load()
			return l != nil && l.ConnInUse(remote)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	c := &counter{m: map[string]int{}}
	l, err := New(s, Config{Logger: testLogger(), Linger: 300 * time.Millisecond, Count: c.add, TCPCheckInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	if bind {
		layer.Store(l)
	}
	return &env{t: t, stack: s, layer: l, counts: c}
}

// An answered outbound TCP call whose trunk sends nothing in-dialog
// outlives the stack's TCP idle timeout several times over and ends
// normally (S1: it used to end with TransportError once the idle timeout
// closed the trunk connection).
func TestOutboundTCPCallOutlivesIdleTimeout(t *testing.T) {
	e := newIdleEnv(t, true)
	p := newPeer(t, e, sip.TCP)
	od, _, _ := answered(t, e, p)
	if !e.layer.ConnInUse(p.addr) {
		t.Fatalf("ConnInUse(%v) false during the call", p.addr)
	}
	expectNoEvent(t, od, 5*keepIdle)
	if err := od.Bye(sip.Reason{}); err != nil {
		t.Fatal(err)
	}
	p.nextReq(siplib.BYE)
	expect[ByeCompleted](t, od)
	expectClosed(t, od)
	deadline := time.Now().Add(waitTimeout)
	for e.layer.ConnInUse(p.addr) {
		if time.Now().After(deadline) {
			t.Fatal("ConnInUse still true after the dialog left the table")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Without the hook, the same call is cut by the idle timeout: this is the
// failure the hook exists for, kept as a check that the test above would
// catch a regression.
func TestOutboundTCPCallCutByIdleTimeoutWithoutHook(t *testing.T) {
	e := newIdleEnv(t, false)
	p := newPeer(t, e, sip.TCP)
	od, _, _ := answered(t, e, p)
	ev := expect[TransportError](t, od)
	if !ev.Answered {
		t.Fatalf("TransportError %+v, want Answered", ev)
	}
}

// ConnInUse counts the TCP calls per peer; a UDP call never counts.
func TestConnInUseCountsTCPDialogsOnly(t *testing.T) {
	e := newEnv(t, nil)
	p := newPeer(t, e, sip.UDP)
	od, _, _ := answered(t, e, p)
	if e.layer.ConnInUse(p.addr) {
		t.Fatal("ConnInUse true for a UDP dialog")
	}
	_ = od.Bye(sip.Reason{})
}
