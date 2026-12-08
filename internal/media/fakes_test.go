package media

import (
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/rtp"
	"github.com/sapieonic/gossip/internal/ws"
)

var t0 = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

// fakeTrunk stands in for an *rtp.Stream. Tests push inbound frames and DTMF on unbuffered
// channels and play the pacer by calling pull.
type fakeTrunk struct {
	inbound chan rtp.Frame
	dtmf    chan rtp.DTMFEvent

	mu      sync.Mutex
	src     rtp.FrameSource
	flushes int
	holds   []bool
	lastRTP time.Time
}

func newFakeTrunk() *fakeTrunk {
	return &fakeTrunk{inbound: make(chan rtp.Frame), dtmf: make(chan rtp.DTMFEvent)}
}

func (f *fakeTrunk) Inbound() <-chan rtp.Frame     { return f.inbound }
func (f *fakeTrunk) DTMF() <-chan rtp.DTMFEvent    { return f.dtmf }
func (f *fakeTrunk) SetSource(src rtp.FrameSource) { f.mu.Lock(); f.src = src; f.mu.Unlock() }
func (f *fakeTrunk) Flush()                        { f.mu.Lock(); f.flushes++; f.mu.Unlock() }
func (f *fakeTrunk) SetHold(h bool)                { f.mu.Lock(); f.holds = append(f.holds, h); f.mu.Unlock() }

func (f *fakeTrunk) LastRTP() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastRTP
}

func (f *fakeTrunk) setLastRTP(t time.Time) { f.mu.Lock(); f.lastRTP = t; f.mu.Unlock() }

func (f *fakeTrunk) source() rtp.FrameSource {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.src
}

func (f *fakeTrunk) flushCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.flushes
}

// pull plays one pacer tick.
func (f *fakeTrunk) pull(t *testing.T) (rtp.Frame, bool) {
	t.Helper()
	eventually(t, "frame source installed", func() bool { return f.source() != nil })
	return f.source().NextFrame()
}

// fakeConsumer stands in for a *ws.Conn.
type fakeConsumer struct {
	recv chan ws.InFrame
	done chan struct{}

	mu       sync.Mutex
	err      error
	sent     []ws.OutFrame
	advanced time.Duration
	sendErr  error
}

func newFakeConsumer() *fakeConsumer {
	return &fakeConsumer{recv: make(chan ws.InFrame), done: make(chan struct{})}
}

func (c *fakeConsumer) Send(f ws.OutFrame) error {
	if err := ws.CheckOutFrame(f); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sendErr != nil {
		return c.sendErr
	}
	c.sent = append(c.sent, f)
	return nil
}

func (c *fakeConsumer) Recv() <-chan ws.InFrame { return c.recv }
func (c *fakeConsumer) Done() <-chan struct{}   { return c.done }

func (c *fakeConsumer) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *fakeConsumer) AdvanceMediaTime(d time.Duration) {
	c.mu.Lock()
	c.advanced += d
	c.mu.Unlock()
}

// finish ends the socket with err, as ws.Conn does.
func (c *fakeConsumer) finish(err error) {
	c.mu.Lock()
	c.err = err
	c.mu.Unlock()
	close(c.done)
}

func (c *fakeConsumer) frames() []ws.OutFrame {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]ws.OutFrame(nil), c.sent...)
}

func (c *fakeConsumer) media() []*ws.Media {
	var out []*ws.Media
	for _, f := range c.frames() {
		if m, ok := f.(*ws.Media); ok {
			out = append(out, m)
		}
	}
	return out
}

func (c *fakeConsumer) marks() []ws.MarkEcho {
	var out []ws.MarkEcho
	for _, f := range c.frames() {
		if m, ok := f.(*ws.MarkEcho); ok {
			out = append(out, *m)
		}
	}
	return out
}

func (c *fakeConsumer) advancedBy() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.advanced
}

// fakeClock drives the bridge's timer ticker by hand.
type fakeClock struct {
	mu    sync.Mutex
	now   time.Time
	tick  chan time.Time
	ready chan struct{}
	once  sync.Once
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: t0, tick: make(chan time.Time), ready: make(chan struct{})}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) NewTicker(time.Duration) rtp.Ticker {
	c.once.Do(func() { close(c.ready) })
	return fakeTicker{c.tick}
}

// advance moves time by d and delivers one tick. It reports false if the bridge stopped
// (errc received a value, which is put back) before taking the tick.
func (c *fakeClock) advance(t *testing.T, d time.Duration, errc chan error) bool {
	t.Helper()
	<-c.ready
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	c.mu.Unlock()
	select {
	case c.tick <- now:
		return true
	case err := <-errc:
		errc <- err
		return false
	case <-time.After(5 * time.Second):
		t.Fatal("bridge did not take the tick")
		return false
	}
}

type fakeTicker struct{ c chan time.Time }

func (t fakeTicker) C() <-chan time.Time { return t.c }
func (fakeTicker) Stop()                 {}

// recTap records what a RecorderTap sees.
type recTap struct {
	mu       sync.Mutex
	trunk    []rtp.Frame
	consumer []rtp.Frame
}

func (r *recTap) Trunk(f rtp.Frame) { r.mu.Lock(); r.trunk = append(r.trunk, f); r.mu.Unlock() }
func (r *recTap) Consumer(f rtp.Frame) {
	r.mu.Lock()
	r.consumer = append(r.consumer, f)
	r.mu.Unlock()
}

func (r *recTap) counts() (trunk, consumer int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.trunk), len(r.consumer)
}

// eventually polls cond for up to 5 s.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// filled returns a frame of byte v.
func filled(v byte) rtp.Frame {
	var f rtp.Frame
	for i := range f {
		f[i] = v
	}
	return f
}

// seqBytes returns n bytes counting from start (mod 251, never the silence code by luck).
func seqBytes(start, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte((start + i) % 251)
	}
	return b
}
