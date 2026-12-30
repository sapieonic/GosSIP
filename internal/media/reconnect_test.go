package media

import (
	"context"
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

// TestBridgeLossWithFramesInFlight: frames the consumer sent just before
// its socket died (still buffered in the receive channel) are not lost:
// their audio is flushed with the queue and their marks are echoed, as
// cleared, in order, on the next socket.
func TestBridgeLossWithFramesInFlight(t *testing.T) {
	for range 20 {
		h := &harness{t: t, trunk: newFakeTrunk(), consumer: newFakeConsumer(), clock: newFakeClock(), errc: make(chan error, 1)}
		h.consumer.recv = make(chan ws.InFrame, 8)
		h.bridge = NewBridge(h.trunk, h.consumer, nil, BridgeConfig{Clock: h.clock, Reconnect: true,
			Start: &ws.Start{Direction: core.DirectionOutbound, Codec: ws.CodecPCMA}})
		ctx, cancel := context.WithCancel(context.Background())
		go func() { h.errc <- h.bridge.Run(ctx) }()
		eventually(t, "frame source installed", func() bool { return h.trunk.source() != nil })
		h.consumer.recv <- ws.InMedia{Payload: seqBytes(0, 480)}
		h.consumer.recv <- ws.InMark{Name: "x"}
		h.consumer.recv <- ws.InMark{Name: "y"}
		h.consumer.finish(ws.ErrPeerClosed)
		_ = h.lost()
		if _, ok := h.trunk.pull(t); ok {
			t.Fatal("audio from the lost socket played")
		}
		next := newFakeConsumer()
		if err := h.bridge.Resume(next, resumedStartFrame()); err != nil {
			t.Fatal(err)
		}
		eventually(t, "echoes on the new socket", func() bool { return len(next.marks()) == 2 })
		if m := next.marks(); m[0].Name != "x" || m[1].Name != "y" || !m[0].Cleared || !m[1].Cleared {
			t.Fatalf("echoes %+v", m)
		}
		if len(h.consumer.marks()) != 0 {
			t.Fatalf("old socket got echoes %+v", h.consumer.marks())
		}
		cancel()
		if err := <-h.errc; err != nil && !errors.Is(err, context.Canceled) {
			t.Logf("Run = %v", err)
		}
	}
}

// TestBridgeHeldEchoesSayWhatHappenedToTheAudio: not every echo held over a reconnect is
// cleared. A mark whose audio the drop flushed is; a mark with no audio left before it at the
// drop (it was sent on an empty queue, or its audio had just been played) had nothing cleared
// and keeps cleared=false. The loss is entered directly, so that which frames were still
// unread at the drop does not depend on the scheduler.
func TestBridgeHeldEchoesSayWhatHappenedToTheAudio(t *testing.T) {
	trunk, old := newFakeTrunk(), newFakeConsumer()
	b := NewBridge(trunk, old, nil, BridgeConfig{Clock: newFakeClock(), Reconnect: true})
	// Played, but its echo not yet picked up when the socket drops.
	b.onConsumerFrame(ws.InMedia{Payload: seqBytes(0, 160)})
	b.onConsumerFrame(ws.InMark{Name: "played"})
	if _, ok := b.play.NextFrame(); !ok {
		t.Fatal("nothing to play")
	}
	// Unread at the drop.
	recv := make(chan ws.InFrame, 8)
	recv <- ws.InMark{Name: "nothing-queued"}
	recv <- ws.InMedia{Payload: seqBytes(0, 160)}
	recv <- ws.InMark{Name: "flushed"}
	b.enterGap(recv, ErrStreamLost)
	next := newFakeConsumer()
	b.leaveGap(resumeReq{consumer: next, start: *resumedStartFrame()})

	want := []ws.MarkEcho{{Name: "played"}, {Name: "nothing-queued"}, {Name: "flushed", Cleared: true}}
	got := next.marks()
	if len(got) != len(want) {
		t.Fatalf("%d echoes on the new socket, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i].Name != w.Name || got[i].Cleared != w.Cleared {
			t.Errorf("echo %d = %s cleared=%t, want %s cleared=%t", i, got[i].Name, got[i].Cleared, w.Name, w.Cleared)
		}
	}
	if n := len(old.marks()); n != 0 {
		t.Errorf("%d echoes on the dropped socket", n)
	}
}
