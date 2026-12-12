package telemetry

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// GosSIP's batch processor (ADR 0032 §6): a bounded queue that never blocks the caller,
// one goroutine per signal that sends batches by size or interval with one export in
// flight, and every lost item counted. The SDK's own batch processors are not used: they
// cannot count drops.

// batcher batches items of one signal for export.
type batcher[T any] struct {
	o        *OTel
	st       *signalState
	q        chan T
	maxBatch int
	interval time.Duration
	timeout  time.Duration
	export   func(context.Context, []T) error

	held      atomic.Int64 // taken from q and not yet exported or dropped
	closed    atomic.Bool
	flushReq  chan chan struct{}
	stopping  chan struct{}
	stopOnce  sync.Once
	done      chan struct{}
	runCtx    context.Context // cancelled when the shutdown budget ends
	cancelRun context.CancelFunc
}

// batcherConfig sizes a batcher.
type batcherConfig struct {
	queue, maxBatch   int
	interval, timeout time.Duration
}

func newBatcher[T any](o *OTel, st *signalState, c batcherConfig, export func(context.Context, []T) error) *batcher[T] {
	b := &batcher[T]{
		o: o, st: st,
		q:        make(chan T, c.queue),
		maxBatch: c.maxBatch, interval: c.interval, timeout: c.timeout,
		export:   export,
		flushReq: make(chan chan struct{}),
		stopping: make(chan struct{}),
		done:     make(chan struct{}),
	}
	b.runCtx, b.cancelRun = context.WithCancel(context.Background()) //nolint:gosec // cancelled by Shutdown
	st.queued = b.queued
	go b.run()
	return b
}

// queued is the number of items waiting: in the queue, in the batch being built or in
// the export in flight.
func (b *batcher[T]) queued() int { return len(b.q) + int(b.held.Load()) }

// admit reports whether an item may be enqueued now; when not (stopped, or the queue
// full), it counts the drop. A caller that must copy an item before enqueueing it checks
// first, so a full queue costs no copy. enqueue still drops when the queue fills between
// the two.
func (b *batcher[T]) admit() bool {
	if b.closed.Load() {
		b.st.drop(DropShutdown, 1)
		return false
	}
	if len(b.q) == cap(b.q) {
		b.st.drop(DropQueueFull, 1)
		return false
	}
	return true
}

// enqueue hands it to the batcher without ever blocking: with the queue full it is
// dropped and counted.
func (b *batcher[T]) enqueue(it T) {
	if b.closed.Load() {
		b.st.drop(DropShutdown, 1)
		return
	}
	select {
	case b.q <- it:
	default: // guard:M34
		b.st.drop(DropQueueFull, 1)
	}
}

func (b *batcher[T]) run() {
	defer close(b.done)
	tick := time.NewTicker(b.interval)
	defer tick.Stop()
	buf := make([]T, 0, b.maxBatch)
	for {
		select {
		case it := <-b.q:
			b.held.Add(1)
			buf = append(buf, it)
			if len(buf) >= b.maxBatch {
				buf = b.send(buf)
			}
		case <-tick.C:
			buf = b.send(buf)
		case ack := <-b.flushReq:
			buf = b.drain(buf)
			close(ack)
		case <-b.stopping:
			buf = b.drain(buf)
			// What the shutdown budget did not allow to be sent.
			n := len(buf)
			for len(b.q) > 0 {
				<-b.q
				n++
			}
			b.held.Add(-int64(len(buf)))
			b.st.drop(DropShutdown, n)
			return
		}
	}
}

// drain sends buf and the items queued now, in batches, until they are sent or the
// shutdown budget ends; it returns what is left unsent.
func (b *batcher[T]) drain(buf []T) []T {
	for n := len(b.q); ; {
		for ; n > 0 && len(buf) < b.maxBatch; n-- {
			buf = append(buf, <-b.q)
			b.held.Add(1)
		}
		if len(buf) == 0 || b.runCtx.Err() != nil {
			return buf
		}
		buf = b.send(buf)
	}
}

// send exports buf (if not empty) and counts the outcome; it returns an empty buffer.
func (b *batcher[T]) send(buf []T) []T {
	if len(buf) == 0 {
		return buf
	}
	n := len(buf)
	ctx, cancel := context.WithTimeout(b.runCtx, b.timeout)
	err := b.export(ctx, buf)
	cancel()
	switch {
	case err == nil:
		b.o.exportSucceeded(b.st, n)
	case b.runCtx.Err() != nil:
		b.st.drop(DropShutdown, n) // cut short by the end of the shutdown budget
	default:
		b.st.drop(DropExportFailed, n)
		b.o.exportFailed(b.st, err)
	}
	b.held.Add(-int64(n))
	return make([]T, 0, b.maxBatch) // the exporter may still refer to the old one
}

// ForceFlush sends everything queued when it is called and waits for it, or for ctx.
func (b *batcher[T]) ForceFlush(ctx context.Context) error {
	if b.closed.Load() {
		return nil
	}
	ack := make(chan struct{})
	select {
	case b.flushReq <- ack:
	case <-b.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-ack:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// shutdownGrace is how long Shutdown waits, after its ctx ended, for the worker to count
// what it could not send (an exporter honouring its ctx returns at once).
const shutdownGrace = 50 * time.Millisecond

// Shutdown stops intake, sends what is queued until ctx ends and counts the rest as
// shutdown drops. Later calls return nil.
func (b *batcher[T]) Shutdown(ctx context.Context) error {
	first := false
	b.stopOnce.Do(func() {
		first = true
		b.closed.Store(true)
		if ctx.Err() != nil {
			b.cancelRun() // no budget left: cut the export in flight short at once
		}
		stop := context.AfterFunc(ctx, b.cancelRun)
		defer stop()
		close(b.stopping)
		select {
		case <-b.done:
		case <-ctx.Done():
			select {
			case <-b.done:
			case <-time.After(shutdownGrace):
			}
		}
		b.cancelRun()
	})
	if !first {
		return nil
	}
	return ctx.Err()
}

// stopOnce runs a processor's shutdown once and remembers its error: OTel.Shutdown calls
// it directly after the SDK provider's Shutdown, which skips its processors when its ctx
// has ended.
type stopOnce struct {
	once sync.Once
	err  error
}

func (s *stopOnce) do(f func() error) error {
	s.once.Do(func() { s.err = f() })
	return s.err
}

// spanProcessor feeds sampled spans to a batcher.
type spanProcessor struct {
	b    *batcher[sdktrace.ReadOnlySpan]
	exp  sdktrace.SpanExporter
	stop stopOnce
}

func (p *spanProcessor) OnStart(context.Context, sdktrace.ReadWriteSpan) {}

func (p *spanProcessor) OnEnd(s sdktrace.ReadOnlySpan) {
	if s.SpanContext().IsSampled() {
		p.b.enqueue(s)
	}
}

func (p *spanProcessor) ForceFlush(ctx context.Context) error { return p.b.ForceFlush(ctx) }

func (p *spanProcessor) Shutdown(ctx context.Context) error {
	return p.stop.do(func() error { return errors.Join(p.b.Shutdown(ctx), p.exp.Shutdown(ctx)) })
}

// logProcessor feeds copies of log records to a batcher.
type logProcessor struct {
	b    *batcher[sdklog.Record]
	exp  sdklog.Exporter
	stop stopOnce
}

// Enabled is true: the slog level check runs before records reach the SDK.
func (p *logProcessor) Enabled(context.Context, sdklog.EnabledParameters) bool { return true }

func (p *logProcessor) OnEmit(_ context.Context, r *sdklog.Record) error {
	if r != nil && p.b.admit() {
		p.b.enqueue(r.Clone())
	}
	return nil
}

func (p *logProcessor) ForceFlush(ctx context.Context) error { return p.b.ForceFlush(ctx) }

func (p *logProcessor) Shutdown(ctx context.Context) error {
	return p.stop.do(func() error { return errors.Join(p.b.Shutdown(ctx), p.exp.Shutdown(ctx)) })
}
