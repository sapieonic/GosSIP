package media

import (
	"errors"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/rtp"
	"github.com/sapieonic/gossip/internal/ws"
)

func (h *harness) lost() error {
	h.t.Helper()
	select {
	case err := <-h.bridge.Lost():
		return err
	case <-time.After(5 * time.Second):
		h.t.Fatal("no loss reported")
		return nil
	}
}

func resumedStartFrame() *ws.Start {
	return &ws.Start{Direction: core.DirectionOutbound, Codec: ws.CodecPCMA, StreamID: "str_new",
		Resumed: true, PreviousStreamID: "str_old"}
}

func TestBridgeReconnect(t *testing.T) {
	var gapHook int
	h := startBridge(t, nil, BridgeConfig{
		Start: &ws.Start{Direction: core.DirectionOutbound, Codec: ws.CodecPCMA}, Reconnect: true,
		Hooks: Hooks{OnGapDrop: func(n int) { gapHook += n }},
	})
	frames := 0
	settle := func() { h.settle(); frames++ }

	// "a" is played on the first socket; "b" and "c" are still pending when it drops.
	h.recv(ws.InMedia{Payload: seqBytes(0, 160)}, ws.InMark{Name: "a"})
	settle()
	h.trunk.pull(t)
	eventually(t, "echo a", func() bool { return len(h.consumer.marks()) == 1 })
	h.recv(ws.InMedia{Payload: seqBytes(0, 320)}, ws.InMark{Name: "b"}, ws.InMedia{Payload: seqBytes(0, 160)}, ws.InMark{Name: "c"})
	settle()

	old := h.consumer
	old.finish(ws.ErrPeerClosed)
	if err := h.lost(); !errors.Is(err, ErrStreamLost) || !errors.Is(err, ws.ErrPeerClosed) {
		t.Fatalf("lost = %v", err)
	}
	if !h.running() {
		t.Fatal("Run returned on a loss with Reconnect")
	}
	// During the gap: trunk audio and digits are dropped, the trunk hears silence.
	settle()
	settle()
	h.trunk.dtmf <- rtp.DTMFEvent{Digit: '1', Duration: 100 * time.Millisecond}
	settle()
	if _, ok := h.trunk.pull(t); ok {
		t.Fatal("queued audio played after the loss")
	}
	if n := len(old.marks()); n != 1 {
		t.Fatalf("old socket got %d echoes, want 1", n)
	}

	next := newFakeConsumer()
	if err := h.bridge.Resume(next, resumedStartFrame()); err != nil {
		t.Fatal(err)
	}
	eventually(t, "start and echoes on the new socket", func() bool { return len(next.frames()) == 3 })
	settle()
	eventually(t, "media on the new socket", func() bool { return len(next.frames()) == 4 })
	got := next.frames()
	if len(got) != 4 {
		t.Fatalf("new socket frames = %d (%v), want start, 2 echoes, media", len(got), got)
	}
	st, ok := got[0].(*ws.Start)
	if !ok || !st.Resumed || st.PreviousStreamID != "str_old" || st.MediaTimeMS != int64(20*(frames-1)) {
		t.Fatalf("start = %+v, want resumed at %d ms", got[0], 20*(frames-1))
	}
	for i, name := range []string{"b", "c"} {
		m, ok := got[1+i].(*ws.MarkEcho)
		if !ok || m.Name != name || !m.Cleared {
			t.Fatalf("frame %d = %+v, want %s cleared", 1+i, got[1+i], name)
		}
	}
	if _, ok := got[3].(*ws.Media); !ok {
		t.Fatalf("frame 3 = %T, want media", got[3])
	}
	s := h.bridge.Stats()
	if s.GapFrames != 3 || gapHook != 3 || s.GapDTMF != 1 || s.Losses != 1 || s.Resumes != 1 ||
		s.MarksPlayed != 1 || s.MarksCleared != 2 || s.Clears != 0 {
		t.Fatalf("stats = %+v (hook %d)", s, gapHook)
	}

	// Consumer audio and marks flow on the new socket; a second loss is reported too.
	h.recv2(next, ws.InMark{Name: "d"})
	eventually(t, "echo d", func() bool { return len(next.marks()) == 3 })
	next.finish(ws.ErrPingTimeout)
	if err := h.lost(); !errors.Is(err, ws.ErrPingTimeout) {
		t.Fatalf("second loss = %v", err)
	}
}

func (h *harness) recv2(c *fakeConsumer, frames ...ws.InFrame) {
	for _, f := range frames {
		c.recv <- f
	}
}

func TestBridgeReconnectStoppedSocketEndsRun(t *testing.T) {
	h := startBridge(t, nil, BridgeConfig{Reconnect: true})
	h.consumer.finish(ws.ErrStopped)
	if err := h.wait(); err != nil {
		t.Fatalf("Run = %v, want nil", err)
	}
}

func TestBridgeNoRTPTimerRunsDuringGap(t *testing.T) {
	h := startBridge(t, nil, BridgeConfig{Reconnect: true, NoRTPTimeout: time.Second})
	h.consumer.finish(ws.ErrPeerClosed)
	_ = h.lost()
	for h.clock.advance(t, 500*time.Millisecond, h.errc) {
	}
	if err := h.wait(); !errors.Is(err, ErrMediaTimeout) {
		t.Fatalf("Run = %v, want ErrMediaTimeout", err)
	}
}

func TestBridgeResumePending(t *testing.T) {
	h := startBridge(t, nil, BridgeConfig{Reconnect: true})
	// Not lost: the request waits in the channel; a second one is refused.
	if err := h.bridge.Resume(newFakeConsumer(), resumedStartFrame()); err != nil {
		t.Fatal(err)
	}
	if err := h.bridge.Resume(newFakeConsumer(), resumedStartFrame()); !errors.Is(err, ErrResumePending) {
		t.Fatalf("second Resume = %v", err)
	}
}

func TestBridgeResumedSocketAlreadyGone(t *testing.T) {
	h := startBridge(t, nil, BridgeConfig{Reconnect: true})
	h.recv(ws.InMedia{Payload: seqBytes(0, 160)}, ws.InMark{Name: "a"})
	h.settle()
	h.consumer.finish(ws.ErrPeerClosed)
	_ = h.lost()
	dead := newFakeConsumer()
	dead.sendErr = ws.ErrClosed
	dead.finish(ws.ErrPeerClosed)
	if err := h.bridge.Resume(dead, resumedStartFrame()); err != nil {
		t.Fatal(err)
	}
	_ = h.lost() // the dead socket is reported lost in turn
	next := newFakeConsumer()
	if err := h.bridge.Resume(next, resumedStartFrame()); err != nil {
		t.Fatal(err)
	}
	eventually(t, "parked echo on the third socket", func() bool { return len(next.marks()) == 1 })
	if m := next.marks()[0]; m.Name != "a" || !m.Cleared {
		t.Fatalf("echo = %+v", m)
	}
}
