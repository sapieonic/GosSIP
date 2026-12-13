package recording

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/rtp"
)

const (
	testCallA = "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7"
	testCallB = "call_01KBZ3W9ZZ8Y7X6W5V4T3S2R1Q"
	testCallC = "call_01KBZ3X0AB1CD2EF3GH4JK5MN6"
)

var testEpoch = time.Date(2026, 12, 8, 10, 15, 9, 880_000_000, time.UTC)

// fakeClock advances only when Set/Advance or Sleep is called; sleeps return at once.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	sleeps []time.Duration
}

func newFakeClock() *fakeClock { return &fakeClock{now: testEpoch} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.sleeps = append(c.sleeps, d)
	c.mu.Unlock()
	return nil
}

func (c *fakeClock) Sleeps() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.sleeps...)
}

func testMeta(callID string) Meta {
	ref := "lead-48213"
	return Meta{
		CallID: callID, Consumer: "agency", Direction: core.DirectionOutbound, ClientRef: &ref,
		Bucket: "agency-call-recordings", Region: "ap-south-1", Prefix: "gossip/",
		CallbackURLs: callbacks.CallbackURLs{Recording: "https://agency.internal/rec"},
		NextSequence: 3,
	}
}

func newTestSpool(t *testing.T, dir string, clk Clock) *Spool {
	t.Helper()
	s, err := NewSpool(SpoolOptions{Dir: dir, Clock: clk, TapQueue: 4096}) // tests tap faster than real time
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// patternFrame returns a frame whose bytes depend on seed and position.
func patternFrame(seed int) rtp.Frame {
	var f rtp.Frame
	for i := range f {
		f[i] = byte(seed*31 + i*7)
	}
	return f
}

func decoded(f rtp.Frame) []int16 {
	out := make([]int16, len(f))
	rtp.ALawToPCM(out, f[:])
	return out
}

// sinkEvent is one callback the fake sink received, with its encoded body.
type sinkEvent struct {
	Event *callbacks.Recording
	Body  []byte
	URLs  callbacks.CallbackURLs
}

// fakeSink emulates the dispatcher's sequencing and validates every body against the
// contract.
type fakeSink struct {
	t *testing.T
	// outcome decides each event's result (default: delivered); a nil result pointer
	// means done is never called (the process dies with the event queued).
	outcome func(n int, e sinkEvent) *callbacks.Result
	mu      sync.Mutex
	seq     map[string]int64
	urls    map[string]callbacks.CallbackURLs
	traces  map[string]trace.SpanContext
	events  []sinkEvent
	ch      chan sinkEvent
}

func newFakeSink(t *testing.T) *fakeSink {
	return &fakeSink{t: t, seq: map[string]int64{}, urls: map[string]callbacks.CallbackURLs{}, traces: map[string]trace.SpanContext{}, ch: make(chan sinkEvent, 16)}
}

func (s *fakeSink) BeginCall(callID string, cfg callbacks.CallConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cfg.NextSequence > s.seq[callID] {
		s.seq[callID] = cfg.NextSequence
	}
	s.urls[callID] = cfg.URLs
	s.traces[callID] = cfg.Trace
}

func (s *fakeSink) trace(callID string) trace.SpanContext {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.traces[callID]
}

func (s *fakeSink) EmitNotify(ev callbacks.Event, done func(callbacks.Result)) {
	s.mu.Lock()
	h := ev.Header()
	if s.seq[h.CallID] == 0 {
		s.seq[h.CallID] = 1
	}
	h.Sequence = s.seq[h.CallID]
	s.seq[h.CallID]++
	body, err := callbacks.Encode(ev)
	if err != nil {
		s.t.Errorf("encode: %v", err)
	}
	if err := contract.ValidateCallback(body); err != nil {
		s.t.Errorf("callback does not match the contract: %v\n%s", err, body)
	}
	rec, _ := ev.(*callbacks.Recording)
	e := sinkEvent{Event: rec, Body: body, URLs: s.urls[h.CallID]}
	s.events = append(s.events, e)
	n := len(s.events)
	outcome := s.outcome
	s.mu.Unlock()
	s.ch <- e
	r := &callbacks.Result{Delivered: true}
	if outcome != nil {
		r = outcome(n, e)
	}
	if r != nil {
		r.EventID, r.CallID, r.Sequence = h.EventID, h.CallID, h.Sequence
		done(*r)
	}
}

func (s *fakeSink) setOutcome(f func(n int, e sinkEvent) *callbacks.Result) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.outcome = f
}

func (s *fakeSink) EndCall(callID string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.seq[callID]
	delete(s.seq, callID)
	return n
}

func (s *fakeSink) wait(t *testing.T) sinkEvent {
	t.Helper()
	select {
	case e := <-s.ch:
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a callback")
		return sinkEvent{}
	}
}

// recObserver records observer calls.
type recObserver struct {
	mu       sync.Mutex
	uploaded []int // attempts
	// truncated counts uploads of truncated recordings.
	truncated int
	failed    int
	gaveUp    []string
	sizes     [][2]int64
	gaveCh    chan string
}

func newRecObserver() *recObserver { return &recObserver{gaveCh: make(chan string, 8)} }

func (o *recObserver) Uploaded(it SpoolItem, attempts int, _ time.Duration) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.uploaded = append(o.uploaded, attempts)
	if it.Truncated {
		o.truncated++
	}
}

func (o *recObserver) truncatedUploads() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.truncated
}

func (o *recObserver) UploadFailed(SpoolItem, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.failed++
}

func (o *recObserver) GaveUp(it SpoolItem, _ error) {
	o.mu.Lock()
	o.gaveUp = append(o.gaveUp, it.CallID)
	o.mu.Unlock()
	o.gaveCh <- it.CallID
}

func (o *recObserver) SpoolSize(n int, b int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.sizes = append(o.sizes, [2]int64{int64(n), b})
}

func (o *recObserver) snapshot() (uploaded []int, failed int, gaveUp []string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]int(nil), o.uploaded...), o.failed, append([]string(nil), o.gaveUp...)
}

// recordCall records n slots of both sides, one frame per side per 20 ms, and closes.
func recordCall(t *testing.T, s *Spool, clk *fakeClock, m Meta, n int) SpoolItem {
	t.Helper()
	r, err := s.Start(m)
	if err != nil {
		t.Fatal(err)
	}
	start := clk.Now()
	for i := range n {
		clk.Set(start.Add(time.Duration(i) * rtp.FrameDuration))
		r.Trunk(patternFrame(i))
		r.Consumer(patternFrame(i + 1000))
	}
	clk.Set(start.Add(time.Duration(n) * rtp.FrameDuration))
	return closeAndWait(t, r)
}

// closeAndWait closes a recorder and waits for its finalisation.
func closeAndWait(t *testing.T, r *Recorder) SpoolItem {
	t.Helper()
	if it, err := r.Close(); err != nil || it.State != StateClosing {
		t.Fatalf("Close = %+v, %v", it, err)
	}
	it, err := r.Wait()
	if err != nil {
		t.Fatal(err)
	}
	return it
}

// waitWritten waits until the writer has taken n frames from the tap queue.
func waitWritten(t *testing.T, r *Recorder, n int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st := r.Stats()
		if st.Frames[0]+st.Frames[1] >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("writer took %d frames, want %d", st.Frames[0]+st.Frames[1], n)
		}
		time.Sleep(time.Millisecond)
	}
}

func readMeta(t *testing.T, dir, callID string) SpoolItem {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, callID+metaSuffix))
	if err != nil {
		t.Fatal(err)
	}
	var it SpoolItem
	if err := json.Unmarshal(b, &it); err != nil {
		t.Fatal(err)
	}
	return it
}

func parseFile(t *testing.T, path string) WAV {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	w, err := ParseWAV(f)
	if err != nil {
		t.Fatal(err)
	}
	return w
}
