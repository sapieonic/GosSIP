package recording

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/rtp"
)

// failingWriter passes the first n bytes to w, then fails every write with err (a disk
// that fills up mid-call).
type failingWriter struct {
	w   io.Writer
	n   int
	err error
}

func (f *failingWriter) Write(p []byte) (int, error) {
	if f.n <= 0 {
		return 0, f.err
	}
	k := min(len(p), f.n)
	n, err := f.w.Write(p[:k])
	f.n -= n
	if err == nil && k < len(p) {
		err = f.err
	}
	return n, err
}

// injectWriteFailure makes the recorder's audio writes fail with ENOSPC after n bytes
// reach the file.
func injectWriteFailure(r *Recorder, n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bw = bufio.NewWriterSize(&failingWriter{w: r.f, n: n, err: syscall.ENOSPC}, writeBufferSize)
}

// recordTruncated records slots slots with the audio writes failing after one write
// buffer, and returns the closing item (for Enqueue) and the finalised one.
func recordTruncated(t *testing.T, s *Spool, clk *fakeClock, slots int) (closing, final SpoolItem) {
	t.Helper()
	r, err := s.Start(testMeta(testCallA))
	if err != nil {
		t.Fatal(err)
	}
	injectWriteFailure(r, writeBufferSize)
	start := clk.Now()
	for i := range slots {
		clk.Set(start.Add(time.Duration(i) * rtp.FrameDuration))
		r.Trunk(patternFrame(i))
		r.Consumer(patternFrame(i))
		if i%100 == 99 {
			waitPlacedOrFailed(t, r, int64(2*(i+1)))
		}
	}
	r.mu.Lock()
	failed := r.err != nil
	r.mu.Unlock()
	if !failed {
		t.Fatalf("no write error; stats %+v", r.Stats())
	}
	clk.Set(start.Add(time.Duration(slots) * rtp.FrameDuration))
	closing, err = r.Close()
	if err != nil {
		t.Fatal(err)
	}
	final, werr := r.Wait()
	if !errors.Is(werr, syscall.ENOSPC) {
		t.Fatalf("Wait error = %v, want ENOSPC", werr)
	}
	return closing, final
}

// TestTruncatedRecordingFlagged: when audio writes fail mid-call the recording is still
// completed and uploaded with what reached the disk, but it is marked truncated: in the
// spool metadata, in the recording callback (truncated: true, valid against the
// contract) and for the observer (sip_recording_truncated_total).
func TestTruncatedRecordingFlagged(t *testing.T) {
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), nil)
	const slots = 500 // 10 s of audio, far more than one write buffer
	closing, final := recordTruncated(t, e.spool, e.clk, slots)
	if final.State != StateClosed || !final.Truncated {
		t.Fatalf("finalised item %+v, want closed and truncated", final)
	}
	if final.SizeBytes >= HeaderSize+slots*slotBytes {
		t.Fatalf("size %d: not truncated", final.SizeBytes)
	}
	if m := readMeta(t, e.dir, testCallA); !m.Truncated {
		t.Error("truncated not persisted in the spool metadata")
	}
	if err := e.up.Enqueue(closing); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	ev := e.sink.wait(t)
	rec := ev.Event.Recording
	if rec.Status != callbacks.RecordingUploaded || !rec.Truncated || rec.SizeBytes != final.SizeBytes {
		t.Fatalf("callback %+v, want uploaded and truncated", rec)
	}
	if !bytes.Contains(ev.Body, []byte(`"truncated":true`)) {
		t.Errorf("body lacks truncated: true: %s", ev.Body)
	}
	if got := e.obs.truncatedUploads(); got != 1 {
		t.Errorf("observer saw %d truncated uploads, want 1", got)
	}
}

// TestTruncatedSurvivesRestart: the flag is in the metadata, so a truncated recording
// that is uploaded by the next start's scan is still reported truncated.
func TestTruncatedSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock()
	s := newTestSpool(t, dir, clk)
	recordTruncated(t, s, clk, 300) // the process dies before Enqueue

	e := newUploaderEnv(t, dir, newFakeClock(), nil)
	e.run(t)
	ev := e.sink.wait(t)
	if rec := ev.Event.Recording; rec.Status != callbacks.RecordingUploaded || !rec.Truncated {
		t.Fatalf("callback after restart %+v, want uploaded and truncated", rec)
	}
}

// TestCompleteRecordingNotTruncated: a recording without write errors says truncated:
// false explicitly.
func TestCompleteRecordingNotTruncated(t *testing.T) {
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), nil)
	it := recordCall(t, e.spool, e.clk, testMeta(testCallA), 5)
	if it.Truncated {
		t.Fatal("complete recording marked truncated")
	}
	if err := e.up.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	ev := e.sink.wait(t)
	if ev.Event.Recording.Truncated || !bytes.Contains(ev.Body, []byte(`"truncated":false`)) {
		t.Fatalf("callback %s, want truncated: false", ev.Body)
	}
	if got := e.obs.truncatedUploads(); got != 0 {
		t.Errorf("observer saw %d truncated uploads", got)
	}
}

// waitPlacedOrFailed waits until the writer has taken n frames from the tap queue or has
// stopped on a write error (it then ignores further frames), so the queue never overflows.
func waitPlacedOrFailed(t *testing.T, r *Recorder, n int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.mu.Lock()
		done := r.err != nil || r.stats.Frames[0]+r.stats.Frames[1] >= n
		r.mu.Unlock()
		if done {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("writer stuck; stats %+v", r.Stats())
		}
		time.Sleep(time.Millisecond)
	}
}

// crashAfterWriteError records until an audio write fails, then "crashes": the
// recorder is abandoned without Close, as a process killed between the write error
// and finalise's metadata save would leave it. With renamed set the crash comes after
// finalise has completed and renamed the file but before it saved the metadata.
func crashAfterWriteError(t *testing.T, s *Spool, clk *fakeClock, renamed bool) {
	t.Helper()
	r, err := s.Start(testMeta(testCallA))
	if err != nil {
		t.Fatal(err)
	}
	injectWriteFailure(r, writeBufferSize)
	start := clk.Now()
	for i := 0; ; i++ {
		clk.Set(start.Add(time.Duration(i) * rtp.FrameDuration))
		r.Trunk(patternFrame(i))
		r.Consumer(patternFrame(i))
		waitPlacedOrFailed(t, r, int64(2*(i+1)))
		r.mu.Lock()
		failed := r.err != nil
		r.mu.Unlock()
		if failed {
			break
		}
		if i > 1000 {
			t.Fatal("no write error")
		}
	}
	// Kill: the writer goroutine stops touching the spool, nothing else is saved.
	r.mu.Lock()
	_ = r.f.Close()
	r.mu.Unlock()
	if renamed {
		if _, err := finalizeWAV(s.tmpWavPath(testCallA), -1); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(s.tmpWavPath(testCallA), s.wavPath(testCallA)); err != nil {
			t.Fatal(err)
		}
	}
}

// TestTruncatedSurvivesCrashBeforeSave: the process dies after a spool write error but
// before finalise saves the metadata (disk full is when it is most likely to die). The
// next start repairs the file and must still report it truncated, whether the crash
// left <id>.wav.tmp (mid-call) or <id>.wav (between finalise's rename and its save).
func TestTruncatedSurvivesCrashBeforeSave(t *testing.T) {
	for _, renamed := range []bool{false, true} {
		t.Run(map[bool]string{false: "tmp", true: "renamed"}[renamed], func(t *testing.T) {
			dir := t.TempDir()
			clk := newFakeClock()
			crashAfterWriteError(t, newTestSpool(t, dir, clk), clk, renamed)

			e := newUploaderEnv(t, dir, newFakeClock(), nil)
			e.run(t)
			ev := e.sink.wait(t)
			if rec := ev.Event.Recording; rec.Status != callbacks.RecordingUploaded || !rec.Truncated {
				t.Fatalf("callback after crash %+v, want uploaded and truncated", rec)
			}
		})
	}
}
