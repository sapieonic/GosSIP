package recording

import (
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/rtp"
)

// breakWriter makes the recorder's next disk write panic (a nil buffered writer), standing
// in for a bug in the writer goroutine.
func breakWriter(r *Recorder) {
	r.mu.Lock()
	r.bw = nil
	r.mu.Unlock()
}

// A panic in a recording's writer goroutine, while recording or while finalising, is
// contained to that recording: Wait returns (the uploader never hangs) with the
// PanicError, it is counted once, and another recording in the same spool is complete
// (readiness review S3).
func TestWriterPanicContainedToThatRecording(t *testing.T) {
	for _, when := range []string{"recording", "finalising"} {
		t.Run(when, func(t *testing.T) {
			dir := t.TempDir()
			clk := newFakeClock()
			var mu sync.Mutex
			var panics []core.ConsumerID
			s, err := NewSpool(SpoolOptions{Dir: dir, Clock: clk, TapQueue: 4096,
				OnPanic: func(c core.ConsumerID) { mu.Lock(); panics = append(panics, c); mu.Unlock() }})
			if err != nil {
				t.Fatal(err)
			}
			r, err := s.Start(testMeta(testCallA))
			if err != nil {
				t.Fatal(err)
			}
			other, err := s.Start(testMeta(testCallB))
			if err != nil {
				t.Fatal(err)
			}
			start := clk.Now()
			tap := func(i int) {
				clk.Set(start.Add(time.Duration(i) * rtp.FrameDuration))
				for _, rec := range []*Recorder{r, other} {
					rec.Trunk(patternFrame(i))
					rec.Consumer(patternFrame(i + 1000))
				}
			}
			for i := range 5 {
				tap(i)
			}
			waitWritten(t, r, 10)
			breakWriter(r)
			if when == "recording" {
				for i := 5; i < 10; i++ {
					tap(i)
				}
				waitWritten(t, other, 20)
			}
			clk.Set(start.Add(10 * rtp.FrameDuration))

			if _, err := r.Close(); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			var werr error
			go func() { _, werr = r.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("Wait hangs after the writer panicked")
			}
			if pe, ok := core.AsPanic(werr); !ok || pe.Component != core.ComponentRecorder {
				t.Fatalf("Wait error = %v, want a recorder PanicError", werr)
			}
			if s.isActive(testCallA) {
				t.Error("call id still active after the panic")
			}
			mu.Lock()
			if len(panics) != 1 || panics[0] != "agency" {
				t.Errorf("OnPanic calls %v", panics)
			}
			mu.Unlock()

			it := closeAndWait(t, other)
			if it.State != StateClosed || it.SizeBytes != HeaderSize+10*BlockAlign*rtp.FrameSamples {
				t.Errorf("other recording %+v", it)
			}
		})
	}
}
