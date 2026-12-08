package recording

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
)

// gatedStore is a MemStore whose Put blocks until released or its context ends.
type gatedStore struct {
	*MemStore
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func newGatedStore() *gatedStore {
	return &gatedStore{MemStore: NewMemStore(), started: make(chan struct{}, 8), release: make(chan struct{})}
}

func (g *gatedStore) Put(ctx context.Context, o Object, body io.ReadSeeker) error {
	g.started <- struct{}{}
	select {
	case <-g.release:
		return g.MemStore.Put(ctx, o, body)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *gatedStore) open() { g.once.Do(func() { close(g.release) }) }

func waitChan(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// startRun runs the uploader and returns a channel with Run's result.
func startRun(e *uploaderEnv) <-chan error {
	done := make(chan error, 1)
	go func() { done <- e.up.Run(context.Background()) }()
	return done
}

// An upload in flight when Stop is called finishes (stored, callback emitted) before
// Stop returns; Run returns nil.
func TestUploaderStopLetsInFlightUploadFinish(t *testing.T) {
	gs := newGatedStore()
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), func(o *UploaderOptions) { o.Store = gs })
	it := recordCall(t, e.spool, e.clk, testMeta(testCallA), 20)
	if err := e.up.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	runDone := startRun(e)
	waitChan(t, gs.started, "the upload to start")

	stopped := make(chan error, 1)
	go func() { stopped <- e.up.Stop(context.Background()) }()
	select {
	case err := <-stopped:
		t.Fatalf("Stop returned %v with an upload in flight", err)
	case <-time.After(50 * time.Millisecond):
	}
	gs.open()
	select {
	case err := <-stopped:
		if err != nil {
			t.Errorf("Stop = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return")
	}
	if err := <-runDone; err != nil {
		t.Errorf("Run = %v", err)
	}
	if _, ok := gs.Get(it.Location()); !ok {
		t.Error("in-flight upload was not completed")
	}
	select {
	case ev := <-e.sink.ch:
		if ev.Event.CallID != testCallA {
			t.Errorf("callback for %s", ev.Event.CallID)
		}
	default:
		t.Error("no recording callback emitted before Stop returned")
	}
	// The callback outcome (delivered) was applied before Stop returned.
	if e.up.Pending() != 0 || exists(e.spool.metaPath(testCallA)) {
		t.Errorf("pending %d; metadata still in the spool", e.up.Pending())
	}
}

// When Stop's ctx ends, attempts in flight are cancelled and their items stay in the
// spool for the next start.
func TestUploaderStopCancelsAttemptsWhenCtxEnds(t *testing.T) {
	gs := newGatedStore()
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), func(o *UploaderOptions) { o.Store = gs })
	it := recordCall(t, e.spool, e.clk, testMeta(testCallA), 20)
	if err := e.up.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	runDone := startRun(e)
	waitChan(t, gs.started, "the upload to start")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := e.up.Stop(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Stop = %v, want deadline exceeded", err)
	}
	if err := <-runDone; err != nil {
		t.Errorf("Run = %v", err)
	}
	if gs.Len() != 0 {
		t.Error("object stored despite cancellation")
	}
	if got := readMeta(t, e.dir, testCallA); got.State != StateClosed {
		t.Errorf("spool state %s, want closed", got.State)
	}
	if err := e.up.Run(context.Background()); err == nil {
		t.Error("Run after Stop succeeded")
	}
}

// Stop waits for recording callback outcomes reported while running; one reported after
// Stop is applied synchronously, so nothing of the Uploader runs once the dispatcher has
// closed.
func TestUploaderStopTracksCallbackOutcomes(t *testing.T) {
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), nil)
	var mu sync.Mutex
	var dones []func(callbacks.Result)
	// The sink keeps each done function, to be called later.
	e.up.o.Callbacks = &deferSink{fakeSink: e.sink, onDone: func(d func(callbacks.Result)) {
		mu.Lock()
		dones = append(dones, d)
		mu.Unlock()
	}}
	it := recordCall(t, e.spool, e.clk, testMeta(testCallA), 20)
	if err := e.up.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	runDone := startRun(e)
	e.sink.wait(t)
	if err := e.up.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := <-runDone; err != nil {
		t.Errorf("Run = %v", err)
	}
	mu.Lock()
	if len(dones) != 1 {
		mu.Unlock()
		t.Fatalf("%d done functions", len(dones))
	}
	d := dones[0]
	mu.Unlock()
	// Delivered after Stop: applied before done returns.
	d(callbacks.Result{Delivered: true})
	if exists(e.spool.metaPath(testCallA)) || e.up.Pending() != 0 {
		t.Error("delivered outcome after Stop not applied synchronously")
	}
}

// deferSink hands each done function to onDone instead of calling it.
type deferSink struct {
	*fakeSink
	onDone func(func(callbacks.Result))
}

func (s *deferSink) EmitNotify(ev callbacks.Event, done func(callbacks.Result)) {
	s.fakeSink.EmitNotify(ev, func(callbacks.Result) {})
	s.onDone(done)
}

// Stop without Run returns at once, and Run then refuses to start.
func TestUploaderStopBeforeRun(t *testing.T) {
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := e.up.Stop(ctx); err != nil {
		t.Fatalf("Stop = %v", err)
	}
	if err := e.up.Stop(ctx); err != nil {
		t.Fatalf("second Stop = %v", err)
	}
	if err := e.up.Run(ctx); err == nil {
		t.Error("Run after Stop succeeded")
	}
}
