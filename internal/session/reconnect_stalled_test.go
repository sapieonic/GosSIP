package session

import (
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/telemetry"
)

func reconnectCount(t *testing.T, mt *telemetry.Metrics, result string) float64 {
	t.Helper()
	return counterSum(t, mt, "sip_media_ws_reconnects_total", map[string]string{"consumer": string(agency), "result": result})
}

// TestReconnectStalledConsumerBoundedByWindow: a consumer whose reader is stalled accepts
// every upgrade but never answers a ping, so each resumed socket dies on its ping timeout.
// An accepted upgrade is not a reconnect: the window that started at the first drop keeps
// running across such sockets, and the call ends stream_lost when it passes, instead of
// spending a ping timeout per reconnect (about 90 s).
func TestReconnectStalledConsumerBoundedByWindow(t *testing.T) {
	var mt *telemetry.Metrics
	r := newRig(t, withReconnect(testWindow, 0), withMetrics(t, &mt))
	id, d := r.connect(baseReq())
	b := r.answer(d)
	r.socks.setStalled(true)

	b.lost <- errPeerLost // the first socket, which worked, drops
	b.waitResume(t)       // a new socket is accepted at once but never answers
	r.clock.Advance(6 * time.Second)
	if v, _ := r.m.Get(agency, id); v.State != core.StateAnswered {
		t.Fatalf("state %s inside the window", v.State)
	}
	b.lost <- errPeerLost // it dies on its ping timeout, still inside the window
	b.waitResume(t)       // redialled at once; the window is not renewed
	r.clock.Advance(testWindow - 6*time.Second)

	reason := wantBye(r, d)
	if reason.String() != `Q.850;cause=16;text="stream_lost"` {
		t.Fatalf("BYE reason %s", reason)
	}
	d.push(dialog.ByeCompleted{Code: 200})
	r.endedAs(id, core.StatusCompleted, core.ReasonStreamLost, core.EndedBySystem)
	if ok, failed := reconnectCount(t, mt, telemetry.ReconnectOK), reconnectCount(t, mt, telemetry.ReconnectFailed); ok != 0 || failed != 1 {
		t.Fatalf("reconnects ok=%v failed=%v, want 0 and 1", ok, failed)
	}
}

// TestReconnectCompletesWhenSocketAnswers: a resumed socket that proves the consumer reads
// it (pong or frame) completes the reconnect: the window stops, and a later drop gets a
// whole new window.
func TestReconnectCompletesWhenSocketAnswers(t *testing.T) {
	var mt *telemetry.Metrics
	r := newRig(t, withReconnect(testWindow, 0), withMetrics(t, &mt))
	id, d := r.connect(baseReq())
	b := r.answer(d)
	r.socks.setStalled(true)

	b.lost <- errPeerLost
	b.waitResume(t)
	r.clock.Advance(3 * time.Second)
	r.socks.all()[1].markAlive()
	eventually(t, "reconnect ok", func() bool { return reconnectCount(t, mt, telemetry.ReconnectOK) == 1 })
	if r.clock.hasTimer(testWindow - 3*time.Second) {
		t.Fatal("window still pending after the socket answered")
	}
	r.clock.Advance(testWindow)
	if v, _ := r.m.Get(agency, id); v.State != core.StateAnswered {
		t.Fatalf("state %s after the window, want answered", v.State)
	}

	// A later drop starts a new, whole window.
	b.lost <- errPeerLost
	b.waitResume(t)
	r.waitTimer(testWindow)
	r.clock.Advance(testWindow)
	wantBye(r, d)
	d.push(dialog.ByeCompleted{Code: 200})
	r.endedAs(id, core.StatusCompleted, core.ReasonStreamLost, core.EndedBySystem)
	if failed := reconnectCount(t, mt, telemetry.ReconnectFailed); failed != 1 {
		t.Fatalf("reconnects failed=%v", failed)
	}
}
