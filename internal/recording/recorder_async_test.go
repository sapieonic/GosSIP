package recording

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/rtp"
)

// stallWriter blocks the recorder's writer (as a disk stall would: the writer holds mu
// while it writes) until the returned function is called.
func stallWriter(r *Recorder) (release func()) {
	r.mu.Lock()
	return r.mu.Unlock
}

// returnsWithin fails the test if fn does not return within d.
func returnsWithin(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s blocked", what)
	}
}

// TestRecorderTapsNeverBlock is the regression test for disk writes on the media path:
// while the writer is stalled the taps return at once, and frames beyond the queue are
// dropped and counted.
func TestRecorderTapsNeverBlock(t *testing.T) {
	clk := newFakeClock()
	s, err := NewSpool(SpoolOptions{Dir: t.TempDir(), Clock: clk, TapQueue: 8})
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.Start(testMeta(testCallA))
	if err != nil {
		t.Fatal(err)
	}
	release := stallWriter(r)
	returnsWithin(t, 2*time.Second, "taps", func() {
		for i := range 100 {
			r.Trunk(patternFrame(i))
			r.Consumer(patternFrame(i))
		}
	})
	release()
	closeAndWait(t, r)
	st := r.Stats()
	got := st.Frames[0] + st.Frames[1] + st.Overflow[0] + st.Overflow[1]
	if got != 200 || st.Overflow[0]+st.Overflow[1] < 200-8-1 {
		t.Fatalf("stats %+v", st)
	}
}

// TestRecorderPlacesFramesAtTapTime checks that alignment uses the time a frame was
// tapped, not the time the writer gets to it.
func TestRecorderPlacesFramesAtTapTime(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock()
	s := newTestSpool(t, dir, clk)
	r, err := s.Start(testMeta(testCallA))
	if err != nil {
		t.Fatal(err)
	}
	release := stallWriter(r)
	const n = 40
	for i := range n {
		clk.Set(testEpoch.Add(time.Duration(i) * rtp.FrameDuration))
		r.Trunk(patternFrame(i))
		r.Consumer(patternFrame(i + 1000))
	}
	clk.Set(testEpoch.Add(n * rtp.FrameDuration))
	release()
	it := closeAndWait(t, r)
	if it.DurationMS != n*20 {
		t.Fatalf("duration %d", it.DurationMS)
	}
	w := parseFile(t, filepath.Join(dir, testCallA+".wav"))
	for i := range n {
		if !slices.Equal(frameAt(w.Trunk, i), decoded(patternFrame(i))) ||
			!slices.Equal(frameAt(w.Consumer, i), decoded(patternFrame(i+1000))) {
			t.Fatalf("slot %d misplaced", i)
		}
	}
	if st := r.Stats(); st.Padded != [2]int64{} || st.Dropped != [2]int64{} {
		t.Fatalf("stats %+v", st)
	}
}

// TestRecorderCloseIsCheap is the regression test for finalisation on the call actor:
// Close returns a closing item at once while the writer is stalled; the finalised item
// comes from Wait.
func TestRecorderCloseIsCheap(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock()
	s := newTestSpool(t, dir, clk)
	r, err := s.Start(testMeta(testCallA))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 25 {
		clk.Set(testEpoch.Add(time.Duration(i) * rtp.FrameDuration))
		r.Trunk(patternFrame(i))
		r.Consumer(patternFrame(i))
	}
	clk.Set(testEpoch.Add(500 * time.Millisecond))
	release := stallWriter(r)
	var it SpoolItem
	returnsWithin(t, 2*time.Second, "Close", func() {
		var err error
		if it, err = r.Close(); err != nil {
			t.Error(err)
		}
	})
	if it.State != StateClosing || it.DurationMS != 500 || !it.EndedAt.Equal(clk.Now()) || it.SHA256 != "" {
		t.Fatalf("closing item %+v", it)
	}
	select {
	case <-r.Done():
		t.Fatal("finalised while the writer is stalled")
	default:
	}
	if got := readMeta(t, dir, testCallA); got.State != StateRecording {
		t.Fatalf("metadata state %s before finalisation", got.State)
	}
	release()
	final, err := r.Wait()
	if err != nil || final.State != StateClosed || final.SHA256 == "" || final.DurationMS != 500 {
		t.Fatalf("final %+v, %v", final, err)
	}
	if r.Item().SHA256 != final.SHA256 {
		t.Fatal("Item after Wait is not the final item")
	}
	if !exists(filepath.Join(dir, testCallA+".wav")) {
		t.Fatal("not renamed")
	}
}

// TestUploaderWaitsForFinalisation enqueues a closing item, as the session does right
// after Close, and checks that the upload starts only once the file is final and carries
// the NextSequence given to Enqueue.
func TestUploaderWaitsForFinalisation(t *testing.T) {
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), nil)
	r, err := e.spool.Start(testMeta(testCallA))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 10 {
		e.clk.Set(testEpoch.Add(time.Duration(i) * rtp.FrameDuration))
		r.Trunk(patternFrame(i))
		r.Consumer(patternFrame(i))
	}
	e.clk.Set(testEpoch.Add(200 * time.Millisecond))
	release := stallWriter(r)
	it, err := r.Close()
	if err != nil {
		t.Fatal(err)
	}
	it.NextSequence = 6
	returnsWithin(t, 2*time.Second, "Enqueue", func() {
		if err := e.up.Enqueue(it); err != nil {
			t.Error(err)
		}
	})
	if !e.up.Uploading(testCallA) {
		t.Fatal("not uploading after Enqueue")
	}
	e.run(t)
	time.Sleep(20 * time.Millisecond)
	if e.store.Puts() != 0 {
		t.Fatal("uploaded before the file was final")
	}
	release()
	ev := e.sink.wait(t)
	final, _ := r.Wait()
	final.NextSequence = 6
	checkUploaded(t, e, ev, final, 6)
}

// TestUploaderRepairsFailedFinalisation: when the writer cannot complete the file, the
// uploader repairs it as the start-up scan would and still uploads it.
func TestUploaderRepairsFailedFinalisation(t *testing.T) {
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), nil)
	r, err := e.spool.Start(testMeta(testCallA))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 150 { // enough for buffered audio to reach the disk
		e.clk.Set(testEpoch.Add(time.Duration(i) * rtp.FrameDuration))
		r.Trunk(patternFrame(i))
		r.Consumer(patternFrame(i))
	}
	waitWritten(t, r, 300)
	release := stallWriter(r)
	_ = r.f.Close() // the writer's file handle fails
	it, err := r.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.up.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	release()
	if _, err := r.Wait(); err == nil {
		t.Fatal("finalisation did not fail")
	}
	e.run(t)
	ev := e.sink.wait(t)
	if ev.Event.Recording.DurationMS == 0 || ev.Event.Recording.SHA256 == "" {
		t.Fatalf("repaired recording %+v", ev.Event.Recording)
	}
	if _, ok := e.store.Get(it.Location()); !ok {
		t.Fatal("not stored")
	}
}

// D1: when the finalisation fails and nothing can be repaired (the audio is gone), the
// recording is given up and the failed recording callback goes out.
func TestUploaderGivesUpLostRecording(t *testing.T) {
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), nil)
	r, err := e.spool.Start(testMeta(testCallA))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		e.clk.Set(testEpoch.Add(time.Duration(i) * rtp.FrameDuration))
		r.Trunk(patternFrame(i))
		r.Consumer(patternFrame(i))
	}
	waitWritten(t, r, 40)
	release := stallWriter(r)
	_ = r.f.Close()                                                    // the writer's file handle fails
	_ = os.Remove(filepath.Join(e.dir, testCallA+wavSuffix+tmpSuffix)) // and the audio is gone
	it, err := r.Close()
	if err != nil {
		t.Fatal(err)
	}
	it.NextSequence = 5
	if err := e.up.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	release()
	e.run(t)
	ev := e.sink.wait(t)
	if r := ev.Event.Recording; r.Status != callbacks.RecordingFailed || r.FailureReason != callbacks.RecordingAudioLost ||
		ev.Event.Sequence != 5 || ev.Event.EventID != it.EventID {
		t.Fatalf("callback %+v", ev.Event)
	}
	select {
	case <-e.obs.gaveCh:
	case <-time.After(5 * time.Second):
		t.Fatal("GaveUp not reported")
	}
	eventually(t, "item settled", func() bool { return e.up.Pending() == 0 })
	if !exists(filepath.Join(e.dir, FailedDir, testCallA+metaSuffix)) || exists(filepath.Join(e.dir, testCallA+metaSuffix)) {
		t.Fatal("failed metadata not moved to failed/ after the callback settled")
	}
	if e.store.Puts() != 0 {
		t.Fatal("uploaded a lost recording")
	}
}
