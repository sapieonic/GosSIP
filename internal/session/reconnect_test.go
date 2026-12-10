package session

import (
	"errors"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/media"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/ws"
)

const testWindow = 10 * time.Second

func withReconnect(window time.Duration, maxN int) func(*Config, *Deps) {
	return func(c *Config, _ *Deps) {
		c.StreamReconnectWindow = window
		c.StreamReconnectMax = maxN
	}
}

var errPeerLost = errors.Join(media.ErrStreamLost, ws.ErrPeerClosed)

func (b *fakeBridge) waitResume(t *testing.T) fakeResume {
	t.Helper()
	select {
	case r := <-b.resumed:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("bridge not resumed")
	}
	return fakeResume{}
}

func (r *rig) waitDials(n int) {
	r.t.Helper()
	eventually(r.t, "dials", func() bool { return r.socks.dials() >= n })
}

func (r *rig) waitTimer(d time.Duration) {
	r.t.Helper()
	eventually(r.t, "timer "+d.String(), func() bool { return r.clock.hasTimer(d) })
}

func (r *rig) endedAs(id string, st core.Status, reason core.Reason, by core.EndedBy) {
	r.t.Helper()
	v := r.waitEnded(id)
	if v.Status != st || v.Reason != reason || v.EndedBy != by || !v.Answered {
		r.t.Fatalf("ended %s/%q/%s answered=%v, want %s/%q/%s", v.Status, v.Reason, v.EndedBy, v.Answered, st, reason, by)
	}
	h := r.oneHangup(id)
	if h.Status != st || h.Reason != reason {
		r.t.Fatalf("hangup %s/%q", h.Status, h.Reason)
	}
	r.checkReleased()
}

func TestRedialDelay(t *testing.T) {
	want := []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second, 2 * time.Second, 2 * time.Second}
	for i, w := range want {
		if got := redialDelay(i + 1); got != w {
			t.Errorf("redialDelay(%d) = %v, want %v", i+1, got, w)
		}
	}
}

func TestReconnectDisabledByDefault(t *testing.T) {
	r := newRig(t)
	_, d := r.connect(baseReq())
	if b := r.answer(d); b.cfg.Reconnect {
		t.Fatal("bridge reconnects with a zero window")
	}
}

func TestReconnectResumesOnANewSocket(t *testing.T) {
	r := newRig(t, withReconnect(testWindow, 0))
	id, d := r.connect(baseReq())
	b := r.answer(d)
	if !b.cfg.Reconnect {
		t.Fatal("bridge not configured to reconnect")
	}
	first := b.cfg.Start
	// The first redial fails; the second, 250 ms later, succeeds.
	r.socks.script(nil, ws.ErrUnavailable, nil)
	b.lost <- errPeerLost
	r.waitDials(2)
	r.waitTimer(250 * time.Millisecond)
	if n := r.socks.dials(); n != 2 {
		t.Fatalf("dials before back-off = %d", n)
	}
	r.clock.Advance(250 * time.Millisecond)
	res := b.waitResume(t)
	st := res.start
	if !st.Resumed || st.PreviousStreamID != first.StreamID || st.StreamID == first.StreamID || st.CallID != id ||
		st.CallID != first.CallID || st.From != first.From || st.Codec != first.Codec || st.TrunkID != first.TrunkID {
		t.Fatalf("resumed start %+v (first %+v)", st, first)
	}
	socks := r.socks.all()
	if len(socks) != 2 || res.sock != socks[1] {
		t.Fatalf("resumed with %v, want the new socket", res.sock)
	}
	urls, opts := r.socks.dialLog()
	for i := range urls {
		if urls[i] != baseReq().StreamURL || opts[i].CallID != id || opts[i].Consumer != string(agency) {
			t.Fatalf("dial %d: %s %+v", i, urls[i], opts[i])
		}
	}
	// The window no longer applies once resumed.
	r.clock.Advance(testWindow)
	if v, _ := r.m.Get(agency, id); v.State != core.StateAnswered {
		t.Fatalf("state %s after the window, want answered", v.State)
	}

	// A second drop reconnects again, from the second stream.
	b.lost <- errPeerLost
	st2 := b.waitResume(t).start
	if st2.PreviousStreamID != st.StreamID || st2.StreamID == st.StreamID {
		t.Fatalf("second resume %+v", st2)
	}

	if _, err := r.m.Hangup(agency, id); err != nil {
		t.Fatal(err)
	}
	wantBye(r, d)
	d.push(dialog.ByeCompleted{Code: 200})
	r.endedAs(id, core.StatusCompleted, core.ReasonNone, core.EndedByLocal)
	if stop := r.lastStop(); stop != ws.StopConsumerHangup {
		t.Fatalf("stop on the live socket %q", stop)
	}
}

func TestReconnectWindowExpires(t *testing.T) {
	r := newRig(t, withReconnect(testWindow, 0))
	id, d := r.connect(baseReq())
	b := r.answer(d)
	r.socks.script(nil, ws.ErrUnavailable, ws.ErrUnavailable, ws.ErrUnavailable, ws.ErrUnavailable,
		ws.ErrUnavailable, ws.ErrUnavailable, ws.ErrUnavailable, ws.ErrUnavailable, ws.ErrUnavailable)
	b.lost <- errPeerLost
	// Redials at 0, 0.25, 0.75, 1.75, 3.75, 5.75, 7.75, 9.75 s; the window ends at 10 s.
	elapsed := time.Duration(0)
	for _, step := range []time.Duration{250, 500, 1000, 2000, 2000, 2000, 2000} {
		r.waitTimer(step * time.Millisecond)
		r.clock.Advance(step * time.Millisecond)
		elapsed += step * time.Millisecond
	}
	r.waitDials(8)
	r.clock.Advance(testWindow - elapsed)
	reason := wantBye(r, d)
	if reason.String() != `Q.850;cause=16;text="stream_lost"` {
		t.Fatalf("BYE reason %s", reason)
	}
	d.push(dialog.ByeCompleted{Code: 200})
	r.endedAs(id, core.StatusCompleted, core.ReasonStreamLost, core.EndedBySystem)
	if n := r.socks.dials(); n != 9 {
		t.Fatalf("dials = %d, want 9 (answer + 8 redials)", n)
	}
	select {
	case res := <-b.resumed:
		t.Fatalf("resumed: %+v", res)
	default:
	}
}

func TestHangupDuringReconnect(t *testing.T) {
	r := newRig(t, withReconnect(testWindow, 0))
	id, d := r.connect(baseReq())
	b := r.answer(d)
	gate := make(chan struct{}) // never opened: the redial hangs until the call ends
	r.socks.script(gate)
	b.lost <- errPeerLost
	r.waitDials(2)
	if _, err := r.m.Hangup(agency, id); err != nil {
		t.Fatal(err)
	}
	wantBye(r, d)
	d.push(dialog.ByeCompleted{Code: 200})
	r.endedAs(id, core.StatusCompleted, core.ReasonNone, core.EndedByLocal)
	r.clock.Advance(testWindow) // the window timer is gone
	if n := r.socks.dials(); n != 2 {
		t.Fatalf("dials = %d", n)
	}
}

func TestRemoteByeDuringReconnect(t *testing.T) {
	r := newRig(t, withReconnect(testWindow, 0))
	id, d := r.connect(baseReq())
	b := r.answer(d)
	r.socks.script(nil, ws.ErrUnavailable)
	b.lost <- errPeerLost
	r.waitTimer(250 * time.Millisecond)
	d.push(dialog.RemoteBye{})
	r.endedAs(id, core.StatusCompleted, core.ReasonNone, core.EndedByRemote)
	r.clock.Advance(testWindow)
	if n := r.socks.dials(); n != 2 {
		t.Fatalf("dials = %d", n)
	}
}

func TestMediaTimeoutDuringReconnect(t *testing.T) {
	r := newRig(t, withReconnect(testWindow, 0))
	id, d := r.connect(baseReq())
	b := r.answer(d)
	r.socks.script(make(chan struct{}))
	b.lost <- errPeerLost
	r.waitDials(2)
	b.result <- media.ErrMediaTimeout
	wantBye(r, d)
	d.push(dialog.ByeCompleted{Code: 200})
	r.endedAs(id, core.StatusCompleted, core.ReasonMediaTimeout, core.EndedBySystem)
}

func TestReconnectLimit(t *testing.T) {
	r := newRig(t, withReconnect(testWindow, 2))
	id, d := r.connect(baseReq())
	b := r.answer(d)
	for range 2 {
		b.lost <- errPeerLost
		b.waitResume(t)
	}
	b.lost <- errPeerLost // the third drop is over the limit
	wantBye(r, d)
	d.push(dialog.ByeCompleted{Code: 200})
	r.endedAs(id, core.StatusCompleted, core.ReasonStreamLost, core.EndedBySystem)
	if n := r.socks.dials(); n != 3 {
		t.Fatalf("dials = %d, want 3", n)
	}
}

func TestReconnectSocketAfterEnd(t *testing.T) {
	// The redial succeeds after the call ended: the socket is stopped, never resumed.
	r := newRig(t, withReconnect(testWindow, 0))
	id, d := r.connect(baseReq())
	b := r.answer(d)
	gate := make(chan struct{})
	r.socks.script(gate)
	b.lost <- errPeerLost
	r.waitDials(2)
	d.push(dialog.SessionExpired{})
	close(gate) // races with the cancelled dial: either way nothing leaks
	r.endedAs(id, core.StatusCompleted, core.ReasonSessionExpired, core.EndedBySystem)
	for _, s := range r.socks.all()[1:] {
		eventually(t, "late socket stopped", func() bool { return len(s.stopReasons()) == 1 })
	}
	select {
	case res := <-b.resumed:
		t.Fatalf("resumed: %+v", res)
	default:
	}
}
