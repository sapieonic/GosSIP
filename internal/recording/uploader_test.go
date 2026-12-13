package recording

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
)

type uploaderEnv struct {
	dir   string
	clk   *fakeClock
	spool *Spool
	store *MemStore
	sink  *fakeSink
	obs   *recObserver
	up    *Uploader
}

func newUploaderEnv(t *testing.T, dir string, clk *fakeClock, mod func(*UploaderOptions)) *uploaderEnv {
	t.Helper()
	e := &uploaderEnv{dir: dir, clk: clk, spool: newTestSpool(t, dir, clk), store: NewMemStore(),
		sink: newFakeSink(t), obs: newRecObserver()}
	o := UploaderOptions{
		Spool: e.spool, Store: e.store, Callbacks: e.sink, Clock: clk, Observer: e.obs,
		Rand: func() float64 { return 1 }, // no jitter: delays are exact powers of two
	}
	if mod != nil {
		mod(&o)
	}
	up, err := NewUploader(o)
	if err != nil {
		t.Fatal(err)
	}
	e.up = up
	return e
}

// run starts Run and returns a function that stops it and returns its error.
func (e *uploaderEnv) run(t *testing.T) func() error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.up.Run(ctx) }()
	stopped := false
	stop := func() error {
		if stopped {
			return nil
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("Run did not stop")
			return nil
		}
	}
	t.Cleanup(func() { _ = stop() })
	return stop
}

func checkUploaded(t *testing.T, e *uploaderEnv, ev sinkEvent, it SpoolItem, wantSeq int64) {
	t.Helper()
	r := ev.Event
	if r.Sequence != wantSeq || r.EventID != it.EventID || r.CallID != it.CallID {
		t.Errorf("callback seq %d id %s call %s; want seq %d id %s", r.Sequence, r.EventID, r.CallID, wantSeq, it.EventID)
	}
	if r.Recording.Key != it.Key || r.Recording.SHA256 != it.SHA256 || r.Recording.SizeBytes != it.SizeBytes {
		t.Errorf("callback recording = %+v", r.Recording)
	}
	if ev.URLs != it.CallbackURLs {
		t.Errorf("callback URLs = %+v", ev.URLs)
	}
	obj, ok := e.store.Get(it.Location())
	if !ok {
		t.Fatal("object not stored")
	}
	if obj.ContentType != "audio/wav" || obj.SHA256 != it.SHA256 || int64(len(obj.Body)) != it.SizeBytes {
		t.Errorf("object = %+v", obj.Object)
	}
	if _, err := ParseWAV(bytes.NewReader(obj.Body)); err != nil {
		t.Errorf("stored object is not a WAV: %v", err)
	}
	// Local files are deleted after the callback is queued.
	deadline := time.Now().Add(2 * time.Second)
	for e.up.Pending() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	for _, name := range []string{it.CallID + ".wav", it.CallID + ".json"} {
		if exists(filepath.Join(e.dir, name)) {
			t.Errorf("%s not deleted", name)
		}
	}
}

func TestUploaderRetriesThenSucceeds(t *testing.T) {
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), nil)
	it := recordCall(t, e.spool, e.clk, testMeta(testCallA), 50)
	e.store.FailNext(3, nil)
	it.NextSequence = 5 // after hangup (4), from Dispatcher.EndCall
	if err := e.up.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	if !e.up.Uploading(testCallA) {
		t.Error("not uploading after Enqueue")
	}
	stop := e.run(t)
	ev := e.sink.wait(t)
	checkUploaded(t, e, ev, it, 5)
	if err := stop(); !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v", err)
	}
	if got := e.clk.Sleeps(); !slices.Equal(got, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}) {
		t.Errorf("back-off sleeps = %v", got)
	}
	uploaded, failed, gaveUp := e.obs.snapshot()
	if !slices.Equal(uploaded, []int{4}) || failed != 3 || len(gaveUp) != 0 {
		t.Errorf("observer: uploaded %v failed %d gave up %v", uploaded, failed, gaveUp)
	}
	if e.store.Puts() != 4 {
		t.Errorf("puts = %d", e.store.Puts())
	}
}

func TestUploaderRestartWithPrefilledSpool(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock()

	// Process 1: one closed recording whose uploads fail, one call still recording.
	p1 := newUploaderEnv(t, dir, clk, nil)
	release := make(chan struct{})
	var calls atomic.Int32
	p1.store.FailWith(func(Object) error {
		if calls.Add(1) > 2 {
			<-release // the third attempt is in flight when the process dies
		}
		return errors.New("s3 down")
	})
	closed := recordCall(t, p1.spool, clk, testMeta(testCallA), 50)
	closed.NextSequence = 7
	if err := p1.up.Enqueue(closed); err != nil {
		t.Fatal(err)
	}
	stop1 := p1.run(t)
	deadline := time.Now().Add(5 * time.Second)
	for readMeta(t, dir, testCallA).Attempts < 2 {
		if time.Now().After(deadline) {
			t.Fatal("no failures in process 1")
		}
		time.Sleep(time.Millisecond)
	}
	crashRecordingIn(t, p1.spool, clk, testCallB, 120) // still recording when the process dies
	go func() { time.Sleep(10 * time.Millisecond); close(release) }()
	_ = stop1()
	attempts := readMeta(t, dir, testCallA).Attempts
	if attempts < 2 {
		t.Fatalf("attempts not persisted: %d", attempts)
	}

	// Process 2: a new Spool and Uploader on the same directory.
	p2 := newUploaderEnv(t, dir, clk, nil)
	p2.run(t)
	got := map[string]sinkEvent{}
	for range 2 {
		ev := p2.sink.wait(t)
		got[ev.Event.CallID] = ev
	}
	checkUploaded(t, p2, got[testCallA], closed, 7)
	if ev := got[testCallB]; ev.Event == nil || ev.Event.Sequence != 3 {
		t.Fatalf("repaired recording callback = %+v", ev.Event)
	}
	if ev := got[testCallB].Event; ev.Recording.DurationMS == 0 || ev.Recording.Key != "gossip/2026/12/08/"+testCallB+".wav" {
		t.Errorf("repaired recording = %+v", ev.Recording)
	}
	uploaded, _, _ := p2.obs.snapshot()
	slices.Sort(uploaded)
	if uploaded[0] != 1 || uploaded[1] != attempts+1 {
		t.Errorf("attempts across restart = %v (process 1 made %d)", uploaded, attempts)
	}
}

func TestUploaderGivesUpAfterMaxSpoolAge(t *testing.T) {
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), func(o *UploaderOptions) {
		o.MaxSpoolAge = time.Hour
		o.MaxBackoff = 10 * time.Minute
	})
	e.store.FailWith(func(Object) error { return errors.New("access denied") })
	it := recordCall(t, e.spool, e.clk, testMeta(testCallA), 5)
	if err := e.up.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	select {
	case id := <-e.obs.gaveCh:
		if id != testCallA {
			t.Fatalf("gave up %s", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("never gave up")
	}
	if age := e.clk.Now().Sub(it.ClosedAt); age < time.Hour {
		t.Errorf("gave up after %v, before the maximum spool age", age)
	}
	// D1: the failed recording callback goes out with the stored event id and sequence.
	ev := e.sink.wait(t)
	if r := ev.Event.Recording; r.Status != callbacks.RecordingFailed || r.FailureReason != callbacks.RecordingUploadGaveUp ||
		ev.Event.EventID != it.EventID || ev.Event.Sequence != it.NextSequence || r.Key != it.Key || r.SizeBytes != 0 {
		t.Fatalf("failed callback %+v (item event %s sequence %d)", ev.Event, it.EventID, it.NextSequence)
	}
	deadline := time.Now().Add(2 * time.Second)
	for e.up.Pending() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if e.up.Pending() != 0 {
		t.Error("failed item still pending")
	}
	for _, name := range []string{"failed/" + testCallA + ".wav", "failed/" + testCallA + ".json"} {
		if !exists(filepath.Join(e.dir, name)) {
			t.Errorf("%s missing", name)
		}
	}
	if fi := readMeta(t, filepath.Join(e.dir, FailedDir), testCallA); fi.Attempts < 2 || fi.LastError == "" || fi.FirstFailureAt.IsZero() ||
		fi.State != StateFailed || fi.FailureReason != callbacks.RecordingUploadGaveUp {
		t.Errorf("failed metadata = %+v", fi)
	}
	if n := len(e.sink.events); n != 1 {
		t.Errorf("%d callbacks sent for a failed upload, want 1", n)
	}
}

func TestUploaderEnqueueRaisesSequence(t *testing.T) {
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), nil)
	it := recordCall(t, e.spool, e.clk, testMeta(testCallA), 5)
	if err := e.up.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	it.NextSequence = 9
	if err := e.up.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	if got := readMeta(t, e.dir, testCallA).NextSequence; got != 9 {
		t.Errorf("stored next sequence = %d", got)
	}
	e.run(t)
	checkUploaded(t, e, e.sink.wait(t), it, 9)
	if e.up.Enqueue(SpoolItem{CallID: testCallB}) == nil {
		t.Error("Enqueue accepted an invalid item")
	}
	open := it
	open.State = StateRecording
	if e.up.Enqueue(open) == nil {
		t.Error("Enqueue accepted an open recording")
	}
}

func TestUploaderMissingAudioGivesUp(t *testing.T) {
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), nil)
	it := recordCall(t, e.spool, e.clk, testMeta(testCallA), 5)
	if err := e.up.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(e.dir, testCallA+".wav")); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	select {
	case <-e.obs.gaveCh:
	case <-time.After(5 * time.Second):
		t.Fatal("never gave up")
	}
	if e.store.Puts() != 0 {
		t.Error("uploaded without audio")
	}
	if r := e.sink.wait(t).Event.Recording; r.Status != callbacks.RecordingFailed || r.FailureReason != callbacks.RecordingAudioLost {
		t.Fatalf("callback %+v", r)
	}
}

func TestUploaderCancelDoesNotCountAttempt(t *testing.T) {
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), nil)
	started := make(chan struct{})
	e.store.FailWith(func(Object) error {
		close(started)
		time.Sleep(20 * time.Millisecond) // stands for a slow PUT
		return context.Canceled
	})
	it := recordCall(t, e.spool, e.clk, testMeta(testCallA), 5)
	if err := e.up.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	stop := e.run(t)
	<-started
	if err := stop(); !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v", err)
	}
	if got := readMeta(t, e.dir, testCallA).Attempts; got != 0 {
		t.Errorf("attempts = %d after shutdown", got)
	}
}

func TestUploaderConcurrentConsumersIsolated(t *testing.T) {
	// One consumer's bucket is broken; the other's uploads still go through.
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), func(o *UploaderOptions) { o.Workers = 2 })
	e.store.FailWith(func(o Object) error {
		if o.Bucket == "broken-bucket" {
			return errors.New("no such bucket")
		}
		return nil
	})
	bad := testMeta(testCallA)
	bad.Bucket = "broken-bucket"
	bad.Consumer = core.ConsumerID("voice-core")
	if err := e.up.Enqueue(recordCall(t, e.spool, e.clk, bad, 5)); err != nil {
		t.Fatal(err)
	}
	good := recordCall(t, e.spool, e.clk, testMeta(testCallB), 5)
	if err := e.up.Enqueue(good); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	ev := e.sink.wait(t)
	if ev.Event.CallID != testCallB {
		t.Fatalf("callback for %s", ev.Event.CallID)
	}
}

func TestUploaderSpoolSizeReported(t *testing.T) {
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), nil)
	it := recordCall(t, e.spool, e.clk, testMeta(testCallA), 5)
	if err := e.up.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	e.sink.wait(t)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		e.obs.mu.Lock()
		sizes := slices.Clone(e.obs.sizes)
		e.obs.mu.Unlock()
		if len(sizes) > 0 && sizes[len(sizes)-1] == [2]int64{0, 0} {
			if !slices.Contains(sizes, [2]int64{1, it.SizeBytes}) {
				t.Errorf("sizes = %v", sizes)
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Error("spool size never returned to zero")
}

func TestNewUploaderRequiresDependencies(t *testing.T) {
	if _, err := NewUploader(UploaderOptions{}); err == nil {
		t.Error("accepted empty options")
	}
}

func TestBackoff(t *testing.T) {
	u, _ := NewUploader(UploaderOptions{Spool: &Spool{}, Store: NewMemStore(), Callbacks: newFakeSink(t),
		Rand: func() float64 { return 0 }})
	want := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second}
	for i, w := range want {
		if got := u.backoff(i + 1); got != w {
			t.Errorf("backoff(%d) = %v, want %v", i+1, got, w)
		}
	}
	if got := u.backoff(100); got != DefaultMaxBackoff/2 {
		t.Errorf("backoff(100) = %v", got)
	}
}

// panicStore panics on its first n Puts, then stores (audit DOS-7).
type panicStore struct {
	*MemStore
	n atomic.Int32
}

func (s *panicStore) Put(ctx context.Context, obj Object, body io.ReadSeeker) error {
	if s.n.Add(-1) >= 0 {
		panic("injected upload panic")
	}
	return s.MemStore.Put(ctx, obj, body)
}

// A panic in an upload attempt (it reads the spool and talks to S3) is contained: the
// attempt is retried like a failed one, and the recording is uploaded (audit DOS-7).
func TestUploaderPanicIsRetried(t *testing.T) {
	var n atomic.Int32
	core.SetPanicCounter(func(c string) {
		if c == core.ComponentUploader {
			n.Add(1)
		}
	})
	t.Cleanup(func() { core.SetPanicCounter(nil) })
	var ps *panicStore
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), func(o *UploaderOptions) {
		ps = &panicStore{MemStore: o.Store.(*MemStore)}
		ps.n.Store(2)
		o.Store = ps
	})
	it := recordCall(t, e.spool, e.clk, testMeta(testCallA), 50)
	it.NextSequence = 5
	if err := e.up.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	ev := e.sink.wait(t)
	checkUploaded(t, e, ev, it, 5)
	if n.Load() != 2 {
		t.Fatalf("%d upload panics counted, want 2", n.Load())
	}
}

// bodyKeepingPanicStore panics on its first n Puts, after keeping the body it was given,
// then stores.
type bodyKeepingPanicStore struct {
	*MemStore
	n      int
	mu     sync.Mutex
	bodies []io.ReadSeeker
}

func (s *bodyKeepingPanicStore) Put(ctx context.Context, obj Object, body io.ReadSeeker) error {
	s.mu.Lock()
	if len(s.bodies) < s.n {
		s.bodies = append(s.bodies, body)
		s.mu.Unlock()
		panic("injected upload panic")
	}
	s.mu.Unlock()
	return s.MemStore.Put(ctx, obj, body)
}

// An upload attempt that panics in the store neither leaks the WAV file it opened nor its
// upload span (review D4): each attempt's file is closed and each span ended, as failed.
func TestUploaderPanicClosesFileAndEndsSpan(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	var ps *bodyKeepingPanicStore
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), func(o *UploaderOptions) {
		ps = &bodyKeepingPanicStore{MemStore: o.Store.(*MemStore), n: 3}
		o.Store = ps
		o.TracerProvider = sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
		o.MaxSpoolAge = time.Hour
		o.MaxBackoff = 10 * time.Minute
	})
	it := recordCall(t, e.spool, e.clk, testMeta(testCallA), 5)
	if err := e.up.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	stop := e.run(t)
	e.sink.wait(t)
	if err := stop(); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if len(ps.bodies) != 3 {
		t.Fatalf("%d attempts panicked, want 3", len(ps.bodies))
	}
	for i, b := range ps.bodies {
		f, ok := b.(*os.File)
		if !ok {
			t.Fatalf("attempt %d: body %T", i, b)
		}
		if _, err := f.Read(make([]byte, 1)); !errors.Is(err, os.ErrClosed) {
			t.Errorf("attempt %d: WAV file still open after the panic (read: %v)", i, err)
		}
	}
	spans := rec.Ended()
	if len(spans) != 4 {
		t.Fatalf("%d upload spans ended for 3 attempts that panicked and 1 that stored", len(spans))
	}
	for i, s := range spans[:3] {
		if a := spanAttrs(s); a["outcome"].AsString() != "failed" || s.Status().Code != codes.Error {
			t.Errorf("span %d: %v %v", i, s.Attributes(), s.Status())
		}
	}
}

// A deterministic panic in every upload attempt is a failure like any other: the item
// gives up after the maximum spool age, is moved to failed/, and the failed recording
// callback goes out once (review D4). Before, it was retried for ever and never
// reported.
func TestUploaderPanicGivesUpAfterMaxSpoolAge(t *testing.T) {
	core.SetPanicCounter(func(string) {})
	t.Cleanup(func() { core.SetPanicCounter(nil) })
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), func(o *UploaderOptions) {
		ps := &panicStore{MemStore: o.Store.(*MemStore)}
		ps.n.Store(1 << 30)
		o.Store = ps
		o.MaxSpoolAge = time.Hour
		o.MaxBackoff = 10 * time.Minute
	})
	it := recordCall(t, e.spool, e.clk, testMeta(testCallA), 5)
	if err := e.up.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	select {
	case id := <-e.obs.gaveCh:
		if id != testCallA {
			t.Fatalf("gave up %s", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("an upload that panics every time never gave up")
	}
	if age := e.clk.Now().Sub(it.ClosedAt); age < time.Hour {
		t.Errorf("gave up after %v, before the maximum spool age", age)
	}
	ev := e.sink.wait(t)
	if r := ev.Event.Recording; r.Status != callbacks.RecordingFailed || r.FailureReason != callbacks.RecordingUploadGaveUp {
		t.Fatalf("callback %+v, want the failed recording callback", ev.Event)
	}
	deadline := time.Now().Add(2 * time.Second)
	for e.up.Pending() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	fi := readMeta(t, filepath.Join(e.dir, FailedDir), testCallA)
	if fi.Attempts < 2 || fi.FirstFailureAt.IsZero() || fi.State != StateFailed {
		t.Errorf("failed metadata = %+v", fi)
	}
	if strings.Contains(fi.LastError, "injected") {
		t.Errorf("LastError %q carries the panic value", fi.LastError)
	}
}
