package telemetry

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
)

// stuckExport blocks every export until its ctx ends; started is closed at the first.
type stuckExport struct {
	once    sync.Once
	started chan struct{}
}

func newStuckExport() *stuckExport { return &stuckExport{started: make(chan struct{})} }

func (s *stuckExport) export(ctx context.Context, _ []int) error {
	s.once.Do(func() { close(s.started) })
	<-ctx.Done()
	return ctx.Err()
}

func newTestBatcher(t *testing.T, c batcherConfig, export func(context.Context, []int) error) (*batcher[int], *OTel, *signalState) {
	t.Helper()
	o := &OTel{signals: map[string]*signalState{}}
	st := &signalState{signal: SignalTraces}
	o.signals[SignalTraces] = st
	b := newBatcher(o, st, c, export)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_ = b.Shutdown(ctx)
	})
	return b, o, st
}

// TestBatcherNeverBlocks: with the exporter stuck, enqueueing never waits; what does not
// fit is dropped as queue_full and nothing is lost uncounted (mutation guard M34).
func TestBatcherNeverBlocks(t *testing.T) {
	const items, queue, batch = 10000, 100, 10
	stuck := newStuckExport()
	b, _, st := newTestBatcher(t, batcherConfig{queue: queue, maxBatch: batch, interval: time.Hour, timeout: time.Hour}, stuck.export)

	done := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		for i := range items {
			b.enqueue(i)
		}
		done <- time.Since(start)
	}()
	select {
	case d := <-done:
		if d > 50*time.Millisecond {
			t.Errorf("%d enqueues took %s, want under 50ms", items, d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("enqueue blocked with a stuck exporter")
	}
	<-stuck.started
	s := st.stats()
	if got := s.Dropped[DropQueueFull] + uint64(s.Queued); got != items {
		t.Errorf("queue_full %d + queued %d = %d, want %d", s.Dropped[DropQueueFull], s.Queued, got, items)
	}
	if s.Dropped[DropQueueFull] < items-queue-batch {
		t.Errorf("queue_full = %d, want at least %d", s.Dropped[DropQueueFull], items-queue-batch)
	}

	// Shutdown ends within its budget and counts what was held as shutdown drops.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_ = b.Shutdown(ctx)
	if d := time.Since(start); d > time.Second {
		t.Errorf("Shutdown took %s", d)
	}
	s = st.stats()
	if s.Dropped[DropQueueFull]+s.Dropped[DropShutdown] != items || s.Exported != 0 || s.Queued != 0 {
		t.Errorf("after shutdown: %+v", s)
	}
	b.enqueue(1)
	if got := st.stats().Dropped[DropShutdown]; got != s.Dropped[DropShutdown]+1 {
		t.Errorf("enqueue after shutdown not counted: %d", got)
	}
}

func TestBatcherBatchesAndFlushes(t *testing.T) {
	var (
		mu      sync.Mutex
		batches [][]int
	)
	b, _, st := newTestBatcher(t, batcherConfig{queue: 100, maxBatch: 10, interval: time.Hour, timeout: time.Second},
		func(_ context.Context, items []int) error {
			mu.Lock()
			batches = append(batches, append([]int(nil), items...))
			mu.Unlock()
			return nil
		})
	for i := range 25 {
		b.enqueue(i)
	}
	if err := b.ForceFlush(t.Context()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	n := 0
	for _, bt := range batches {
		if len(bt) > 10 {
			t.Errorf("batch of %d", len(bt))
		}
		for _, v := range bt {
			if v != n {
				t.Fatalf("item %d out of order (%d)", v, n)
			}
			n++
		}
	}
	mu.Unlock()
	if s := st.stats(); n != 25 || s.Exported != 25 || s.Queued != 0 {
		t.Errorf("exported %d items, stats %+v", n, s)
	}
}

func TestBatcherSendsOnInterval(t *testing.T) {
	got := make(chan int, 10)
	b, _, _ := newTestBatcher(t, batcherConfig{queue: 10, maxBatch: 10, interval: 10 * time.Millisecond, timeout: time.Second},
		func(_ context.Context, items []int) error { got <- len(items); return nil })
	b.enqueue(1)
	select {
	case n := <-got:
		if n != 1 {
			t.Errorf("batch of %d", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no export on the interval")
	}
}

func TestBatcherCountsExportFailures(t *testing.T) {
	b, _, st := newTestBatcher(t, batcherConfig{queue: 100, maxBatch: 10, interval: time.Hour, timeout: time.Second},
		func(context.Context, []int) error { return errors.New("boom") })
	for i := range 25 {
		b.enqueue(i)
	}
	if err := b.ForceFlush(t.Context()); err != nil {
		t.Fatal(err)
	}
	s := st.stats()
	if s.Dropped[DropExportFailed] != 25 || s.Failures[FailureOther] != 3 || s.Exported != 0 {
		t.Errorf("stats %+v", s)
	}
	for _, r := range dropReasons {
		if _, ok := s.Dropped[r]; !ok {
			t.Errorf("Dropped lacks %s", r)
		}
	}
	for _, r := range failureReasons {
		if _, ok := s.Failures[r]; !ok {
			t.Errorf("Failures lacks %s", r)
		}
	}
}

// Shutdown sends what is queued while its budget lasts.
func TestBatcherShutdownFlushes(t *testing.T) {
	var mu sync.Mutex
	n := 0
	b, _, st := newTestBatcher(t, batcherConfig{queue: 100, maxBatch: 10, interval: time.Hour, timeout: time.Second},
		func(_ context.Context, items []int) error { mu.Lock(); n += len(items); mu.Unlock(); return nil })
	for i := range 35 {
		b.enqueue(i)
	}
	if err := b.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s := st.stats(); s.Exported != 35 || s.Dropped[DropShutdown] != 0 {
		t.Errorf("stats %+v", s)
	}
	if err := b.Shutdown(t.Context()); err != nil {
		t.Errorf("second Shutdown: %v", err)
	}
	if err := b.ForceFlush(t.Context()); err != nil {
		t.Errorf("ForceFlush after Shutdown: %v", err)
	}
}

// ForceFlush gives up with its ctx when the exporter is stuck.
func TestBatcherFlushWithinDeadline(t *testing.T) {
	stuck := newStuckExport()
	b, _, _ := newTestBatcher(t, batcherConfig{queue: 10, maxBatch: 10, interval: time.Hour, timeout: time.Hour}, stuck.export)
	b.enqueue(1)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := b.ForceFlush(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("ForceFlush = %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("ForceFlush took %s", d)
	}
}

// With the log queue full, OnEmit counts the drop without copying the record (a record
// with attributes beyond its inline ones allocates when cloned).
func TestLogProcessorDropsWithoutCloning(t *testing.T) {
	o := &OTel{signals: map[string]*signalState{}}
	st := &signalState{signal: SignalLogs}
	o.signals[SignalLogs] = st
	stuck := make(chan struct{})
	started := make(chan struct{}, 1)
	b := newBatcher(o, st, batcherConfig{queue: 1, maxBatch: 1, interval: time.Hour, timeout: time.Hour},
		func(ctx context.Context, _ []sdklog.Record) error {
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-ctx.Done():
			case <-stuck:
			}
			return ctx.Err()
		})
	t.Cleanup(func() {
		close(stuck)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_ = b.Shutdown(ctx)
	})
	p := &logProcessor{b: b}
	rec := recordWithAttributes(t, 20)
	_ = p.OnEmit(t.Context(), &rec) // taken by the stuck export
	<-started
	_ = p.OnEmit(t.Context(), &rec) // fills the queue
	if allocs := testing.AllocsPerRun(100, func() { _ = p.OnEmit(t.Context(), &rec) }); allocs != 0 {
		t.Errorf("OnEmit with a full queue: %.1f allocations, want 0", allocs)
	}
	if got := st.stats().Dropped[DropQueueFull]; got != 101 {
		t.Errorf("queue_full = %d, want 101", got)
	}
}

// captureProcessor keeps a copy of the last record emitted.
type captureProcessor struct{ rec sdklog.Record }

func (c *captureProcessor) OnEmit(_ context.Context, r *sdklog.Record) error {
	c.rec = r.Clone()
	return nil
}
func (c *captureProcessor) Enabled(context.Context, sdklog.EnabledParameters) bool { return true }
func (c *captureProcessor) Shutdown(context.Context) error                         { return nil }
func (c *captureProcessor) ForceFlush(context.Context) error                       { return nil }

// recordWithAttributes returns an SDK record with n attributes, made by a real provider.
func recordWithAttributes(t *testing.T, n int) sdklog.Record {
	t.Helper()
	c := &captureProcessor{}
	lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(c))
	var r otellog.Record
	for i := range n {
		r.AddAttributes(attribute.Int(fmt.Sprintf("k%d", i), i))
	}
	lp.Logger("test").Emit(t.Context(), r)
	if c.rec.AttributesLen() != n {
		t.Fatalf("record has %d attributes, want %d", c.rec.AttributesLen(), n)
	}
	return c.rec
}
