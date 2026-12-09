//go:build chaos

package e2e

import (
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/netem"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// chaosTrunk is a simulated trunk whose SIP socket and per-call RTP sockets go through
// netem (see test/netem: the trunk keeps its address, SDP and single RTP source, so the
// edge's source filter and strict latching see a normal peer on a bad network).
type chaosTrunk struct {
	*simtrunk.Trunk
	// SIPToEdge and SIPFromEdge impair the trunk's UDP SIP socket (nil: clean).
	SIPToEdge, SIPFromEdge *netem.Link

	mu  sync.Mutex
	rtp map[string]*netem.Conn // SIP Call-ID → the call's impaired RTP socket
}

// rtpImpair chooses the links of one call's RTP socket (toEdge: what the trunk sends).
type rtpImpair func(callID string) (toEdge, fromEdge *netem.Link)

func newChaosTrunk(t testing.TB, opts simtrunk.Options, toEdge, fromEdge *netem.Link, rtp rtpImpair) *chaosTrunk {
	t.Helper()
	ct := &chaosTrunk{SIPToEdge: toEdge, SIPFromEdge: fromEdge, rtp: map[string]*netem.Conn{}}
	if toEdge != nil || fromEdge != nil {
		opts.WrapSIP = func(pc net.PacketConn) net.PacketConn { return netem.Wrap(pc, toEdge, fromEdge) }
	}
	opts.WrapRTP = func(callID string, pc net.PacketConn) net.PacketConn {
		var out, in *netem.Link
		if rtp != nil {
			out, in = rtp(callID)
		}
		c := netem.Wrap(pc, out, in)
		ct.mu.Lock()
		ct.rtp[callID] = c
		ct.mu.Unlock()
		return c
	}
	ct.Trunk = newTrunk(t, opts)
	return ct
}

// RTP returns the impaired RTP socket of the trunk's call with this SIP Call-ID.
func (c *chaosTrunk) RTP(callID string) *netem.Conn {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rtp[callID]
}

// seed returns the netem seed for this run: GOSSIP_CHAOS_SEED, else a fixed default, so a
// failure can be replayed. The seed is logged.
func seed(t testing.TB, offset uint64) uint64 {
	t.Helper()
	s := uint64(20261209)
	if v := os.Getenv("GOSSIP_CHAOS_SEED"); v != "" {
		if _, err := fmt.Sscan(v, &s); err != nil {
			t.Fatalf("GOSSIP_CHAOS_SEED=%q: %v", v, err)
		}
	}
	t.Logf("netem seed %d (+%d); replay with GOSSIP_CHAOS_SEED=%d", s, offset, s)
	return s + offset
}

// waitSettled waits until the edge has no live call, every RTP port is back in the pool and
// the sip_calls_active gauge is zero: the "no leak" half of the contract.
func (e *edge) waitSettled(t testing.TB, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		free, size := e.app.RTPPorts()
		active := e.app.Calls().Active()
		gauge := 0.0
		for _, line := range strings.Split(e.metrics(t), "\n") {
			if strings.HasPrefix(line, "sip_calls_active{") {
				var v float64
				_, _ = fmt.Sscan(line[strings.LastIndexByte(line, ' ')+1:], &v)
				gauge += v
			}
		}
		if active == 0 && free == size && gauge == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("edge did not settle: %d live calls, %d/%d RTP ports free, sip_calls_active %v",
				active, free, size, gauge)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// requireOneEnding waits up to d for the call's ending and requires exactly one.
func requireOneEnding(t testing.TB, fc *fakeconsumer.Consumer, callID string, d time.Duration) fakeconsumer.Event {
	t.Helper()
	ev, err := fc.WaitEventFunc(ctxT(t, d), "ending of "+callID, func(ev fakeconsumer.Event) bool {
		return ev.CallID == callID && (ev.Event == "hangup" || ev.Event == "inbound-status")
	})
	if err != nil {
		t.Fatalf("no ending for %s: %v; events %v", callID, err, fc.EventNames(callID))
	}
	if n := endings(fc, callID); n != 1 {
		t.Fatalf("call %s has %d endings: %v", callID, n, fc.EventNames(callID))
	}
	return ev
}

// waitTrunkLegsEnded waits until every call the trunk saw has ended: no leg is left up at
// the carrier (each one was answered with a final response, cancelled, or BYEd).
func waitTrunkLegsEnded(t testing.TB, tr *simtrunk.Trunk, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		var open []string
		for _, c := range tr.Calls() {
			if st := c.State(); !st.Ended {
				open = append(open, fmt.Sprintf("%s(to %s, final %d, acked %v)", st.ID, st.To, st.FinalCode, st.Acked))
			}
		}
		if len(open) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d trunk legs still up: %s", len(open), strings.Join(open, ", "))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// metricSum adds up every series of name whose labels contain every fragment (0 if none).
func metricSum(text, name string, labels ...string) float64 {
	sum := 0.0
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(line, name+"{") && !strings.HasPrefix(line, name+" ") {
			continue
		}
		ok := true
		for _, l := range labels {
			ok = ok && strings.Contains(line, l)
		}
		var v float64
		if _, err := fmt.Sscan(line[strings.LastIndexByte(line, ' ')+1:], &v); ok && err == nil {
			sum += v
		}
	}
	return sum
}
