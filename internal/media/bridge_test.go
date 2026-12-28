package media

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/rtp"
	"github.com/sapieonic/gossip/internal/ws"
)

type harness struct {
	t        *testing.T
	trunk    *fakeTrunk
	consumer *fakeConsumer
	clock    *fakeClock
	bridge   *Bridge
	cancel   context.CancelFunc
	errc     chan error
}

func startBridge(t *testing.T, tap RecorderTap, cfg BridgeConfig) *harness {
	t.Helper()
	h := &harness{t: t, trunk: newFakeTrunk(), consumer: newFakeConsumer(), clock: newFakeClock(), errc: make(chan error, 1)}
	cfg.Clock = h.clock
	h.bridge = NewBridge(h.trunk, h.consumer, tap, cfg)
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	go func() { h.errc <- h.bridge.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-h.errc:
			_ = err // already checked by the test, or a normal hang-up
		case <-time.After(5 * time.Second):
			t.Error("Run did not return")
		}
	})
	eventually(t, "frame source installed", func() bool { return h.trunk.source() != nil })
	return h
}

func (h *harness) wait() error {
	h.t.Helper()
	select {
	case err := <-h.errc:
		h.errc <- err // for Cleanup
		return err
	case <-time.After(5 * time.Second):
		h.t.Fatal("Run did not return")
		return nil
	}
}

func (h *harness) running() bool {
	select {
	case err := <-h.errc:
		h.errc <- err
		return false
	default:
		return true
	}
}

func (h *harness) recv(frames ...ws.InFrame) {
	for _, f := range frames {
		h.consumer.recv <- f
	}
}

// settle waits until the bridge has handled everything sent so far: the inputs are
// unbuffered and handled one at a time, so taking a trunk frame proves the previous input is
// done. The trunk frame itself produces one media frame (or one held frame).
func (h *harness) settle() {
	h.trunk.inbound <- rtp.SilenceFrame()
}

func TestBridgeForwardsTrunkAudio(t *testing.T) {
	h := startBridge(t, nil, BridgeConfig{})
	for i := range 3 {
		h.trunk.inbound <- filled(byte(10 + i))
	}
	eventually(t, "3 media frames", func() bool { return len(h.consumer.media()) == 3 })
	for i, m := range h.consumer.media() {
		if !bytes.Equal(m.Payload, bytes.Repeat([]byte{byte(10 + i)}, 160)) {
			t.Fatalf("media %d payload wrong", i)
		}
	}
	if s := h.bridge.Stats(); s.FramesToConsumer != 3 {
		t.Fatalf("FramesToConsumer = %d", s.FramesToConsumer)
	}
}

func TestBridgeSendsStartFirst(t *testing.T) {
	start := &ws.Start{Direction: core.DirectionOutbound, Codec: ws.CodecPCMA}
	h := startBridge(t, nil, BridgeConfig{Start: start})
	h.trunk.inbound <- filled(1)
	eventually(t, "media", func() bool { return len(h.consumer.frames()) == 2 })
	if h.consumer.frames()[0] != start {
		t.Fatalf("first frame is %T, want the start frame", h.consumer.frames()[0])
	}
}

func TestBridgeStartRefused(t *testing.T) {
	c := newFakeConsumer()
	c.sendErr = ws.ErrClosed
	b := NewBridge(newFakeTrunk(), c, nil, BridgeConfig{Start: &ws.Start{Direction: core.DirectionOutbound, Codec: ws.CodecPCMA}})
	if err := b.Run(context.Background()); !errors.Is(err, ws.ErrClosed) {
		t.Fatalf("Run = %v, want ErrClosed", err)
	}
}

// TestBridgeStartOnClosedSocketReconnects: with Reconnect, a socket that closed before its
// start frame could be queued (the consumer dropped right after accepting the upgrade) is
// a loss like any other: Run reports it and carries on, and a resumed socket takes over.
// Before the fix Run returned at once and the call ended stream_lost without a reconnect.
func TestBridgeStartOnClosedSocketReconnects(t *testing.T) {
	c := newFakeConsumer()
	c.sendErr = ws.ErrClosed
	c.finish(ws.ErrPeerClosed)
	b := NewBridge(newFakeTrunk(), c, nil, BridgeConfig{Reconnect: true,
		Start: &ws.Start{Direction: core.DirectionOutbound, Codec: ws.CodecPCMA}})
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- b.Run(ctx) }()
	select {
	case err := <-b.Lost():
		if !errors.Is(err, ErrStreamLost) || !errors.Is(err, ws.ErrPeerClosed) {
			t.Fatalf("lost = %v", err)
		}
	case err := <-errc:
		t.Fatalf("Run returned %v instead of reporting the loss", err)
	case <-time.After(5 * time.Second):
		t.Fatal("no loss reported")
	}
	next := newFakeConsumer()
	if err := b.Resume(next, resumedStartFrame()); err != nil {
		t.Fatal(err)
	}
	eventually(t, "resumed start", func() bool { return len(next.frames()) >= 1 })
	if st, ok := next.frames()[0].(*ws.Start); !ok || !st.Resumed {
		t.Fatalf("first frame on the new socket: %+v", next.frames()[0])
	}
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v", err)
	}
}

func TestBridgeForwardsDTMF(t *testing.T) {
	h := startBridge(t, nil, BridgeConfig{})
	h.trunk.dtmf <- rtp.DTMFEvent{Digit: '5', Duration: 160 * time.Millisecond}
	h.trunk.dtmf <- rtp.DTMFEvent{Digit: '#', Duration: 20 * time.Second} // clamped to the schema max
	var got []*ws.DTMF
	eventually(t, "2 dtmf frames", func() bool {
		got = got[:0]
		for _, f := range h.consumer.frames() {
			if d, ok := f.(*ws.DTMF); ok {
				got = append(got, d)
			}
		}
		return len(got) == 2
	})
	if got[0].Digit != "5" || got[0].DurationMS != 160 || got[1].Digit != "#" || got[1].DurationMS != ws.MaxDTMFDuration {
		t.Fatalf("dtmf = %+v, %+v", *got[0], *got[1])
	}
	if s := h.bridge.Stats(); s.DTMF != 2 {
		t.Fatalf("DTMF = %d", s.DTMF)
	}
}

func TestBridgeConsumerAudioAndMarks(t *testing.T) {
	h := startBridge(t, nil, BridgeConfig{})
	h.recv(ws.InMedia{Payload: seqBytes(0, 320)}, ws.InMark{Name: "a"})
	h.settle()

	f, ok := h.trunk.pull(t)
	if !ok || !bytes.Equal(f[:], seqBytes(0, 160)) {
		t.Fatal("first frame wrong")
	}
	h.settle()
	if m := h.consumer.marks(); len(m) != 0 {
		t.Fatalf("mark echoed early: %v", m)
	}
	f, ok = h.trunk.pull(t)
	if !ok || !bytes.Equal(f[:], seqBytes(160, 160)) {
		t.Fatal("second frame wrong")
	}
	eventually(t, "mark echo", func() bool { return len(h.consumer.marks()) == 1 })
	if m := h.consumer.marks()[0]; m.Name != "a" || m.Cleared {
		t.Fatalf("echo = %+v", m)
	}
	if _, ok := h.trunk.pull(t); ok {
		t.Fatal("expected comfort silence")
	}
}

func TestBridgeMarkOnEmptyQueue(t *testing.T) {
	h := startBridge(t, nil, BridgeConfig{})
	h.recv(ws.InMark{Name: "now"})
	eventually(t, "mark echo", func() bool { return len(h.consumer.marks()) == 1 })
	if m := h.consumer.marks()[0]; m.Name != "now" || m.Cleared {
		t.Fatalf("echo = %+v", m)
	}
}

func TestBridgeClearEchoesMarksInOrder(t *testing.T) {
	h := startBridge(t, nil, BridgeConfig{})
	h.recv(
		ws.InMedia{Payload: seqBytes(0, 160)}, ws.InMark{Name: "a"},
		ws.InMedia{Payload: seqBytes(0, 160)}, ws.InMark{Name: "b"},
		ws.InMedia{Payload: seqBytes(0, 100)}, ws.InMark{Name: "c"},
		ws.InMark{Name: "d"},
		ws.InMedia{Payload: seqBytes(0, 1000)},
	)
	h.settle()
	h.trunk.pull(t) // plays the audio before a
	h.recv(ws.InClear{})
	eventually(t, "4 mark echoes", func() bool { return len(h.consumer.marks()) == 4 })
	want := []ws.MarkEcho{{Name: "a"}, {Name: "b", Cleared: true}, {Name: "c", Cleared: true}, {Name: "d", Cleared: true}}
	for i, m := range h.consumer.marks() {
		if m.Name != want[i].Name || m.Cleared != want[i].Cleared {
			t.Fatalf("echo %d = %+v, want %+v (all: %+v)", i, m, want[i], h.consumer.marks())
		}
	}
	if h.trunk.flushCount() != 1 {
		t.Fatalf("stream flushed %d times, want 1", h.trunk.flushCount())
	}
	if _, ok := h.trunk.pull(t); ok {
		t.Fatal("audio played after clear")
	}
	s := h.bridge.Stats()
	if s.Clears != 1 || s.Marks != 4 || s.MarksPlayed != 1 || s.MarksCleared != 3 || s.ClearedFrames != 8 {
		t.Fatalf("stats = %+v", s)
	}
}

func TestBridgePlayoutCap(t *testing.T) {
	var dropped int
	h := startBridge(t, nil, BridgeConfig{Hooks: Hooks{OnPlayoutDrop: func(n int) { dropped += n }}})
	h.recv(ws.InMedia{Payload: make([]byte, 16000)}, ws.InMedia{Payload: make([]byte, 800)})
	h.settle()
	if s := h.bridge.Stats(); s.PlayoutDrops != 5 {
		t.Fatalf("PlayoutDrops = %d, want 5", s.PlayoutDrops)
	}
	if dropped != 5 { // the hook runs on the bridge goroutine, which settle synchronised with
		t.Fatalf("hook counted %d drops", dropped)
	}
}

func TestBridgeHold(t *testing.T) {
	h := startBridge(t, nil, BridgeConfig{})
	h.bridge.SetHold(true)
	h.trunk.inbound <- filled(1)
	h.trunk.inbound <- filled(2)
	h.settle()
	if n := len(h.consumer.media()); n != 0 {
		t.Fatalf("%d media frames sent while on hold", n)
	}
	eventually(t, "media time advanced by 60ms", func() bool { return h.consumer.advancedBy() == 60*time.Millisecond })
	h.bridge.SetHold(false)
	h.trunk.inbound <- filled(3)
	eventually(t, "media after hold", func() bool { return len(h.consumer.media()) == 1 })
	h.trunk.mu.Lock()
	holds := append([]bool(nil), h.trunk.holds...)
	h.trunk.mu.Unlock()
	if len(holds) != 2 || !holds[0] || holds[1] {
		t.Fatalf("stream SetHold calls = %v", holds)
	}
	if s := h.bridge.Stats(); s.HeldFrames != 3 {
		t.Fatalf("HeldFrames = %d", s.HeldFrames)
	}
}

func TestBridgeMediaTimeout(t *testing.T) {
	h := startBridge(t, nil, BridgeConfig{NoRTPTimeout: 30 * time.Second})
	c := h.clock
	c.advance(t, 10*time.Second, h.errc)
	h.trunk.setLastRTP(c.Now()) // RTP at t+10 s
	c.advance(t, 29*time.Second, h.errc)
	c.advance(t, 0, h.errc) // the previous tick has been evaluated
	if !h.running() {
		t.Fatalf("timed out early: %v", h.wait())
	}
	c.advance(t, 1*time.Second, h.errc) // 30 s since the last RTP
	if err := h.wait(); !errors.Is(err, ErrMediaTimeout) {
		t.Fatalf("Run = %v, want ErrMediaTimeout", err)
	}
	if h.trunk.source() != nil {
		t.Fatal("frame source not removed on return")
	}
}

func TestBridgeMediaTimeoutWithoutAnyRTP(t *testing.T) {
	h := startBridge(t, nil, BridgeConfig{NoRTPTimeout: 30 * time.Second})
	h.clock.advance(t, 29*time.Second, h.errc)
	h.clock.advance(t, 0, h.errc)
	if !h.running() {
		t.Fatal("timed out early")
	}
	h.clock.advance(t, time.Second, h.errc)
	if err := h.wait(); !errors.Is(err, ErrMediaTimeout) {
		t.Fatalf("Run = %v, want ErrMediaTimeout", err)
	}
}

func TestBridgeHoldSuspendsTimer(t *testing.T) {
	h := startBridge(t, nil, BridgeConfig{NoRTPTimeout: 30 * time.Second})
	c := h.clock
	c.advance(t, 20*time.Second, h.errc)
	h.bridge.SetHold(true)
	for range 10 {
		c.advance(t, time.Minute, h.errc) // 10 minutes on hold without RTP
	}
	c.advance(t, 0, h.errc)
	if !h.running() {
		t.Fatalf("timed out on hold: %v", h.wait())
	}
	h.bridge.SetHold(false) // the timer restarts from zero here
	c.advance(t, 29*time.Second, h.errc)
	c.advance(t, 0, h.errc)
	if !h.running() {
		t.Fatalf("timer did not restart from zero after hold: %v", h.wait())
	}
	c.advance(t, time.Second, h.errc)
	if err := h.wait(); !errors.Is(err, ErrMediaTimeout) {
		t.Fatalf("Run = %v, want ErrMediaTimeout", err)
	}
}

func TestBridgeTimeoutDisabled(t *testing.T) {
	h := startBridge(t, nil, BridgeConfig{NoRTPTimeout: -1})
	h.clock.advance(t, time.Hour, h.errc)
	h.clock.advance(t, 0, h.errc)
	if !h.running() {
		t.Fatal("timer fired although disabled")
	}
}

func TestBridgeEnds(t *testing.T) {
	tests := []struct {
		name  string
		end   func(h *harness)
		check func(err error) bool
	}{
		{"stream lost", func(h *harness) { h.consumer.finish(ws.ErrPeerClosed) }, func(err error) bool {
			return errors.Is(err, ErrStreamLost) && errors.Is(err, ws.ErrPeerClosed)
		}},
		{"ping timeout", func(h *harness) { h.consumer.finish(ws.ErrPingTimeout) }, func(err error) bool {
			return errors.Is(err, ErrStreamLost)
		}},
		{"stopped", func(h *harness) { h.consumer.finish(ws.ErrStopped) }, func(err error) bool { return err == nil }},
		{"hangup", func(h *harness) { h.cancel() }, func(err error) bool { return errors.Is(err, context.Canceled) }},
		{"trunk closed", func(h *harness) { close(h.trunk.inbound) }, func(err error) bool { return errors.Is(err, ErrTrunkClosed) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := startBridge(t, nil, BridgeConfig{})
			tt.end(h)
			if err := h.wait(); !tt.check(err) {
				t.Fatalf("Run = %v", err)
			}
			if h.trunk.source() != nil {
				t.Fatal("frame source not removed")
			}
		})
	}
}

func TestBridgeRunTwice(t *testing.T) {
	h := startBridge(t, nil, BridgeConfig{})
	if err := h.bridge.Run(context.Background()); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second Run = %v", err)
	}
}

func TestBridgeRecorderAlignment(t *testing.T) {
	rec := &recTap{}
	h := startBridge(t, rec, BridgeConfig{})
	h.recv(ws.InMedia{Payload: seqBytes(0, 480)})
	h.settle() // one trunk frame
	h.trunk.pull(t)
	// Simulate ticks: one trunk frame and one pacer pull each.
	for i := range 5 {
		h.trunk.inbound <- filled(byte(i + 1))
		h.trunk.pull(t)
	}
	h.settle()
	h.trunk.pull(t)
	eventually(t, "taps", func() bool { tr, co := rec.counts(); return tr == 7 && co == 7 })
	rec.mu.Lock()
	for i := range 3 {
		if !bytes.Equal(rec.consumer[i][:], seqBytes(160*i, 160)) {
			t.Errorf("consumer tap frame %d wrong", i)
		}
	}
	for i := 3; i < 7; i++ {
		if rec.consumer[i] != rtp.SilenceFrame() {
			t.Errorf("consumer tap frame %d is not silence", i)
		}
	}
	for i := 1; i <= 5; i++ {
		if rec.trunk[i] != filled(byte(i)) {
			t.Errorf("trunk tap frame %d wrong", i)
		}
	}
	rec.mu.Unlock()

	// Detach: no more calls.
	h.bridge.SetRecorder(nil)
	h.settle()
	h.trunk.pull(t)
	// The bridge has taken the settling frame but may not have handled it yet: attached too early,
	// rec2 below would see it too.
	eventually(t, "the detached frame", func() bool { return h.bridge.Stats().FramesToConsumer == 8 })
	if tr, co := rec.counts(); tr != 7 || co != 7 {
		t.Fatalf("detached tap still called: %d/%d", tr, co)
	}

	// Attach mid-call: both sides from the next tick, also while on hold.
	rec2 := &recTap{}
	h.bridge.SetRecorder(rec2)
	h.bridge.SetHold(true)
	for range 3 {
		h.trunk.inbound <- filled(9)
		h.trunk.pull(t)
	}
	h.settle()
	h.trunk.pull(t)
	eventually(t, "taps", func() bool { tr, co := rec2.counts(); return tr == 4 && co == 4 })
}

func TestBridgeSendErrorsCounted(t *testing.T) {
	h := startBridge(t, nil, BridgeConfig{})
	h.consumer.mu.Lock()
	h.consumer.sendErr = ws.ErrClosed
	h.consumer.mu.Unlock()
	h.trunk.inbound <- filled(1)
	h.settle()
	eventually(t, "send errors", func() bool { return h.bridge.Stats().SendErrors == 2 })
	if s := h.bridge.Stats(); s.FramesToConsumer != 0 {
		t.Fatalf("FramesToConsumer = %d", s.FramesToConsumer)
	}
}
