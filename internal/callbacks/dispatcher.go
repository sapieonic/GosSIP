package callbacks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/signing"
	"github.com/sapieonic/gossip/internal/telemetry"
)

// Callback request headers that are not part of the signature (api/signing.md §2).
const (
	HeaderEvent           = "X-Gossip-Event"
	HeaderEventID         = "X-Gossip-Event-Id"
	HeaderDeliveryAttempt = "X-Gossip-Delivery-Attempt"
)

// Defaults for Options.
const (
	DefaultRequestTimeout = 5 * time.Second
	// DefaultMaxPendingPerConsumer bounds the events queued for one consumer.
	DefaultMaxPendingPerConsumer = 50_000
	// DefaultMaxPendingPerCall bounds the events queued for one call. A call produces a
	// handful of events, so only a runaway producer reaches it.
	DefaultMaxPendingPerCall = 1_000
	// DefaultStoreTimeout bounds each outbox Store operation.
	DefaultStoreTimeout = 5 * time.Second
	maxResponseDrain    = 64 << 10
)

// Emitter is the narrow interface packages that produce events (session, recording) code
// against; *Dispatcher implements it.
type Emitter interface {
	Emit(ev Event)
}

var _ Emitter = (*Dispatcher)(nil)

// Options configure a Dispatcher. Consumers is required.
type Options struct {
	Consumers Consumers
	// HTTPClient is used for deliveries; its CheckRedirect is replaced so that redirects
	// are never followed. Default: a client on http.DefaultTransport.
	HTTPClient *http.Client
	// RequestTimeout bounds each attempt (default 5 s).
	RequestTimeout time.Duration
	Retry          RetryPolicy
	// MaxPendingPerConsumer bounds the events queued or in flight for one consumer;
	// beyond it that consumer's events are dropped (DropQueueFull) while other consumers
	// are unaffected (default 50 000). A consumer whose endpoint is down fills only its
	// own share.
	MaxPendingPerConsumer int
	// MaxPendingPerCall bounds the events queued or in flight for one call (default
	// 1 000).
	MaxPendingPerCall int
	// MaxPending is an optional overall ceiling on queued events, as a memory guard; 0
	// (the default) means none beyond the per-consumer bounds. When it is reached every
	// consumer's events are dropped, so set it well above MaxPendingPerConsumer times the
	// number of consumers or it reintroduces cross-consumer coupling.
	MaxPending int
	Clock      Clock
	// Rand returns a value in [0, 1) for back-off jitter.
	Rand      func() float64
	Observer  Observer
	Logger    *slog.Logger
	UserAgent string
	// Store is the outbox for events emitted with Emit (ADR 0028); nil or NopStore keeps
	// them in memory only. Events emitted with EmitNotify are never stored: a producer
	// that waits for the outcome persists the event itself (the recording spool), since a
	// done function cannot survive a restart.
	Store Store
	// StoreTimeout bounds each Store operation (default 5 s).
	StoreTimeout time.Duration
	// OnPanic is told about a panic recovered in a call's delivery worker
	// (sip_panics_total{component="callbacks"}); the event is dropped with
	// DropInternalError and the call's later events are still delivered. Optional.
	OnPanic func(consumer core.ConsumerID)
	// TracerProvider makes a callback.deliver client span per attempt (ADR 0034); nil
	// means no tracing.
	TracerProvider trace.TracerProvider
}

// CallConfig is the per-call routing state.
type CallConfig struct {
	// URLs are the per-call overrides from the dial request or the offer answer.
	URLs CallbackURLs
	// NextSequence, when positive, raises the call's next sequence number to at least
	// this value. Used for inbound calls after the offer (2) and for recording callbacks
	// produced from the spool after a restart (the stored next sequence).
	NextSequence int64
	// Trace is the call's span context, the parent of the call's callback.deliver spans;
	// the zero value makes them roots.
	Trace trace.SpanContext
}

// Dispatcher delivers callbacks with one ordered queue per call and at most one request
// in flight per call. Events about the edge itself (Announce) are delivered apart from any
// call. It is safe for concurrent use.
type Dispatcher struct {
	consumers Consumers
	client    *http.Client
	timeout   time.Duration
	retry     RetryPolicy
	maxPend   int // overall ceiling, 0 = none
	maxPerCon int
	maxPerCal int
	clock     Clock
	rnd       func() float64
	obs       Observer
	log       *slog.Logger
	ua        string
	store     Store // nil: no outbox
	storeTO   time.Duration
	onPanic   func(core.ConsumerID)
	tracer    trace.Tracer // nil: no spans

	ctx    context.Context // cancelled to abort in-flight work at the end of Close
	cancel context.CancelFunc
	// announceCtx, a child of ctx, is cancelled when Close begins (Announce).
	announceCtx    context.Context
	cancelAnnounce context.CancelFunc
	wg             sync.WaitGroup
	stats          counters

	mu        sync.Mutex
	calls     map[string]*callQueue
	pending   int
	pendingBy map[core.ConsumerID]int
	closed    bool
}

type callQueue struct {
	nextSeq int64
	urls    CallbackURLs
	trace   trace.SpanContext // the call's span: parent of its callback.deliver spans
	items   []*item
	running bool
	ended   bool
}

type item struct {
	consumer core.ConsumerID
	event    EventName
	callID   string
	eventID  string
	seq      int64
	url      string
	body     []byte
	queuedAt time.Time
	trace    trace.SpanContext // parent of the attempt spans; zero: roots
	done     func(Result)
	// persist: the event goes through the outbox Store; saved: Save was attempted (or
	// the event was restored from the Store). Both are used by the call's goroutine only
	// once the item is queued.
	persist, saved bool
}

func (it *item) pending() Pending {
	return Pending{
		EventID: it.eventID, Consumer: it.consumer, CallID: it.callID, Event: it.event,
		Sequence: it.seq, URL: it.url, Body: it.body, QueuedAt: it.queuedAt,
		TraceParent: telemetry.FormatTraceParent(it.trace),
	}
}

func (it *item) delivery() Delivery {
	return Delivery{Consumer: it.consumer, Event: it.event, CallID: it.callID, EventID: it.eventID, Sequence: it.seq}
}

// NewDispatcher returns a running Dispatcher. Call Close to flush and stop it.
func NewDispatcher(opts Options) (*Dispatcher, error) {
	if opts.Consumers == nil {
		return nil, errors.New("callbacks: Options.Consumers is required")
	}
	client := &http.Client{}
	if opts.HTTPClient != nil {
		c := *opts.HTTPClient
		client = &c
	}
	client.CheckRedirect = noRedirect
	d := &Dispatcher{
		consumers: opts.Consumers,
		client:    client,
		timeout:   opts.RequestTimeout,
		retry:     opts.Retry.withDefaults(),
		maxPend:   max(opts.MaxPending, 0),
		maxPerCon: opts.MaxPendingPerConsumer,
		maxPerCal: opts.MaxPendingPerCall,
		clock:     opts.Clock,
		rnd:       opts.Rand,
		obs:       opts.Observer,
		log:       opts.Logger,
		ua:        opts.UserAgent,
		store:     opts.Store,
		storeTO:   opts.StoreTimeout,
		onPanic:   opts.OnPanic,
		tracer:    tracerOf(opts.TracerProvider),
		calls:     map[string]*callQueue{},
		pendingBy: map[core.ConsumerID]int{},
	}
	if d.timeout <= 0 {
		d.timeout = DefaultRequestTimeout
	}
	if d.maxPerCon <= 0 {
		d.maxPerCon = DefaultMaxPendingPerConsumer
	}
	if d.maxPerCal <= 0 {
		d.maxPerCal = DefaultMaxPendingPerCall
	}
	if d.clock == nil {
		d.clock = realClock{}
	}
	if d.rnd == nil {
		d.rnd = rand.Float64
	}
	if d.log == nil {
		d.log = slog.New(slog.DiscardHandler)
	}
	if d.ua == "" {
		d.ua = "gossip-callbacks/1"
	}
	if _, nop := d.store.(NopStore); nop {
		d.store = nil
	}
	if d.storeTO <= 0 {
		d.storeTO = DefaultStoreTimeout
	}
	d.ctx, d.cancel = context.WithCancel(context.Background())
	d.announceCtx, d.cancelAnnounce = context.WithCancel(d.ctx)
	return d, nil
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// BeginCall sets (or updates) a call's routing. It may be called before the first Emit,
// or again later (for example when an inbound offer answer brings callback URLs). Emit on
// a call that was never begun uses no per-call URLs and starts at sequence 1. A valid
// cfg.Trace becomes the parent of the call's callback.deliver spans; a zero one keeps
// the span context set earlier.
func (d *Dispatcher) BeginCall(callID string, cfg CallConfig) {
	d.mu.Lock()
	defer d.mu.Unlock()
	q := d.queueLocked(callID)
	q.urls = cfg.URLs
	q.ended = false
	if cfg.Trace.IsValid() {
		q.trace = cfg.Trace
	}
	if cfg.NextSequence > q.nextSeq {
		q.nextSeq = cfg.NextSequence
	}
}

// EndCall marks a call finished and returns the next sequence number it would have used
// (store it with a pending recording). The call's state is dropped once its queue is
// empty; events emitted for it later start again from BeginCall's NextSequence.
func (d *Dispatcher) EndCall(callID string) int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	q, ok := d.calls[callID]
	if !ok {
		return 1
	}
	q.ended = true
	if !q.running && len(q.items) == 0 {
		delete(d.calls, callID)
	}
	return q.nextSeq
}

func (d *Dispatcher) queueLocked(callID string) *callQueue {
	q, ok := d.calls[callID]
	if !ok {
		q = &callQueue{nextSeq: 1}
		d.calls[callID] = q
	}
	return q
}

// Emit queues ev for delivery and returns at once; it never waits for the network. It
// fills ev's envelope in place: event name, event_id (when empty), the call's next
// sequence, and occurred_at (when zero). Events that cannot be queued are dropped and
// reported to the Observer.
func (d *Dispatcher) Emit(ev Event) { d.EmitNotify(ev, nil) }

// EmitNotify is Emit with a completion notification: done (if not nil) is called exactly
// once with the event's final outcome, delivered or dropped. It is called without any
// dispatcher lock held, from a dispatcher goroutine, or from EmitNotify itself when the
// event is dropped at once (Result.Attempt is then 0). It must not block. Producers that
// persist events (the recording uploader) use it to forget an event only once it is
// settled.
func (d *Dispatcher) EmitNotify(ev Event, done func(Result)) {
	o, dropped, late := d.enqueue(ev, done)
	if late != nil {
		d.saveLate(late)
	}
	if dropped && done != nil {
		done(o)
	}
}

// enqueue queues ev, or drops it and returns its outcome with dropped true. An event
// emitted after Close that goes through the outbox is returned as late: it is not
// delivered by this Dispatcher but saved to the Store for the next start's Restore.
func (d *Dispatcher) enqueue(ev Event, done func(Result)) (o Result, dropped bool, late *item) {
	h := ev.Header()
	d.mu.Lock()
	defer d.mu.Unlock()
	base := Delivery{Consumer: h.Consumer, Event: ev.Name(), CallID: h.CallID, EventID: h.EventID}
	refuse := func(reason DropReason, err error) (Result, bool, *item) {
		d.drop(base, reason, err)
		return Result{Delivery: base, Reason: reason}, true, nil
	}
	persist := d.store != nil && done == nil
	if h.CallID == "" {
		return refuse(DropInvalidEvent, errNoCallID)
	}
	if d.closed && !persist {
		return refuse(DropClosed, nil)
	}
	c, ok := d.consumers.Consumer(h.Consumer)
	if !ok {
		return refuse(DropUnknownConsumer, nil)
	}
	q := d.calls[h.CallID]
	switch {
	case d.closed:
	case d.maxPend > 0 && d.pending >= d.maxPend,
		d.pendingBy[h.Consumer] >= d.maxPerCon,
		q != nil && len(q.items) >= d.maxPerCal:
		return refuse(DropQueueFull, nil)
	}
	if !d.closed {
		q = d.queueLocked(h.CallID)
	} else if q == nil {
		q = &callQueue{nextSeq: 1} // not kept: nothing more is delivered
	}
	if h.EventID == "" {
		h.EventID = NewEventID()
	}
	h.Sequence = q.nextSeq
	q.nextSeq++
	if h.OccurredAt.IsZero() {
		h.OccurredAt = At(d.clock.Now())
	}
	base.EventID, base.Sequence = h.EventID, h.Sequence
	body, err := Encode(ev)
	if err != nil {
		return refuse(DropInvalidEvent, err)
	}
	target := ResolveURL(ev.Name(), q.urls, c.CallbackURL)
	if target == "" {
		return refuse(DropNoURL, nil)
	}
	it := &item{
		consumer: h.Consumer, event: ev.Name(), callID: h.CallID, eventID: h.EventID,
		seq: h.Sequence, url: target, body: body, queuedAt: d.clock.Now(), trace: q.trace, done: done,
		persist: persist,
	}
	if d.closed {
		// Emitted after Close (a call force-ended after the grace period): this
		// process no longer delivers it, but a durable outbox keeps it (SEC-L3).
		o, dropped, _ = refuse(DropClosed, nil)
		return o, dropped, it
	}
	q.items = append(q.items, it)
	d.pending++
	d.pendingBy[h.Consumer]++
	d.stats.queued.Add(1)
	if !q.running {
		q.running = true
		d.wg.Add(1)
		go d.run(h.CallID, q)
	}
	return Result{}, false, nil
}

// Stats returns cumulative counters.
func (d *Dispatcher) Stats() Stats { return d.stats.snapshot() }

// Pending returns the number of events queued or in flight.
func (d *Dispatcher) Pending() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pending
}

// PendingFor returns the number of events queued or in flight for one consumer.
func (d *Dispatcher) PendingFor(consumer core.ConsumerID) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pendingBy[consumer]
}

// Close stops accepting events and waits until every queued event is delivered or
// abandoned, or until ctx is done. In the latter case in-flight requests and back-off
// waits are cancelled, the rest is dropped (DropShutdown) and ctx.Err() is returned.
// Events emitted after Close are dropped (DropClosed); those that go through the outbox
// Store (Emit, not EmitNotify) are saved to it first, so a durable Store hands them to
// the next start's Restore. Announcements (Announce) are abandoned as soon as Close begins:
// they tell of a process that is about to be gone.
func (d *Dispatcher) Close(ctx context.Context) error {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	d.cancelAnnounce()
	done := make(chan struct{})
	go func() { d.wg.Wait(); close(done) }()
	select {
	case <-done:
		d.cancel()
		return nil
	case <-ctx.Done():
		d.cancel()
		<-done
		return ctx.Err()
	}
}

// run delivers one call's queue (or, with callID "", one announcement) in order, then exits
// when the queue is empty.
func (d *Dispatcher) run(callID string, q *callQueue) {
	defer d.wg.Done()
	for {
		d.mu.Lock()
		if len(q.items) == 0 {
			q.running = false
			if q.ended {
				delete(d.calls, callID)
			}
			d.mu.Unlock()
			return
		}
		it := q.items[0]
		d.mu.Unlock()

		o := d.deliverContained(it, q)

		d.mu.Lock()
		q.items[0] = nil
		q.items = q.items[1:]
		d.pending--
		if n := d.pendingBy[it.consumer] - 1; n > 0 {
			d.pendingBy[it.consumer] = n
		} else {
			delete(d.pendingBy, it.consumer)
		}
		d.mu.Unlock()
		// Notified once the event has left the queue, so done may emit again.
		if it.done != nil {
			d.contain(it, "panic in a callback's done function", func() { it.done(o) })
		}
	}
}

// deliverContained saves, delivers and settles one event. A panic there (a bug, on one
// call's callbacks) drops that event with DropInternalError and leaves the worker, the
// queue's bookkeeping and every other call's callbacks intact (readiness review S3).
func (d *Dispatcher) deliverContained(it *item, q *callQueue) (o Result) {
	o = Result{Delivery: it.delivery(), Reason: DropInternalError}
	d.contain(it, "panic delivering a callback; dropping it", func() {
		d.saveQueued(q)
		r := d.deliver(it, q)
		if it.persist && r.Reason != DropShutdown {
			d.storeDelete(it)
		}
		o = r
	})
	if o.Reason == DropInternalError {
		d.stats.dropped.Add(1)
		if d.obs != nil {
			d.contain(it, "panic in the callback observer", func() { d.obs.Dropped(o.Delivery, DropInternalError) })
		}
	}
	return o
}

// contain runs f and recovers a panic in it: logged with its stack and counted (OnPanic).
func (d *Dispatcher) contain(it *item, msg string, f func()) {
	defer func() {
		v := recover()
		if v == nil {
			return
		}
		pe := core.NewPanicError(core.ComponentCallbacks, v)
		pe.Log(d.log, msg, it.delivery().logAttrs()...)
		if d.onPanic != nil {
			d.onPanic(it.consumer)
		}
	}()
	f()
}

// deliver makes attempts until the event is delivered, dropped, expired or shut down,
// and returns the final outcome.
func (d *Dispatcher) deliver(it *item, q *callQueue) Result {
	info := it.delivery()
	life := d.lifetime(it)
	start := d.clock.Now()
	deadline := start.Add(d.retry.MaxElapsed)
	for attempt := 1; ; attempt++ {
		if life.Err() != nil {
			return d.dropped(info, DropShutdown, nil)
		}
		c, ok := d.consumers.Consumer(it.consumer)
		if !ok {
			return d.dropped(info, DropUnknownConsumer, nil)
		}
		ctx, span := d.startAttempt(life, it, attempt)
		sent := d.clock.Now()
		status, err := d.send(ctx, it, c, attempt)
		info.Attempt, info.HTTPStatus, info.Elapsed = attempt, status, d.clock.Now().Sub(it.queuedAt)
		v, reason := classify(status, err)
		if ao, ok := d.obs.(AttemptObserver); ok {
			ao.Attempted(info, v == verdictDelivered, d.clock.Now().Sub(sent))
		}
		if err != nil && life.Err() != nil {
			telemetry.EndClientSpan(span, OutcomeDropped, string(DropShutdown), status, false)
			return d.dropped(info, DropShutdown, err)
		}
		switch v {
		case verdictDelivered:
			telemetry.EndClientSpan(span, OutcomeDelivered, "", status, true)
			d.stats.delivered.Add(1)
			if d.obs != nil {
				d.obs.Delivered(info)
			}
			return Result{Delivery: info, Delivered: true}
		case verdictDrop:
			telemetry.EndClientSpan(span, OutcomeDropped, reason, status, false)
			return d.dropped(info, DropReason(reason), err)
		}
		delay := d.retry.Delay(attempt, d.rnd())
		if d.clock.Now().Add(delay).After(deadline) {
			telemetry.EndClientSpan(span, OutcomeDropped, string(DropExpired), status, false)
			return d.dropped(info, DropExpired, err)
		}
		telemetry.EndClientSpan(span, OutcomeRetry, reason, status, false)
		d.stats.retried.Add(1)
		if d.obs != nil {
			d.obs.Retried(info, reason)
		}
		d.log.Debug("callback retry", append(info.logAttrs(), "attempt", attempt, "reason", reason, "delay", delay)...)
		// Events queued behind this one meanwhile reach the outbox before the wait.
		d.saveQueued(q)
		if d.clock.Sleep(life, delay) != nil {
			return d.dropped(info, DropShutdown, nil)
		}
	}
}

// startAttempt starts the callback.deliver span of one attempt, a child of the call's
// span context (an announcement's is a root), and returns a context under life that carries
// it (the egress transport injects traceparent from it).
func (d *Dispatcher) startAttempt(life context.Context, it *item, attempt int) (context.Context, trace.Span) {
	ctx, span := telemetry.StartClientSpan(d.tracer, life, it.trace, SpanCallbackDeliver)
	if span.IsRecording() {
		attrs := make([]attribute.KeyValue, 4, 6)
		attrs[0] = attribute.String("event", string(it.event))
		attrs[1] = attribute.String("consumer", string(it.consumer))
		attrs[2] = attribute.Int("attempt", attempt)
		attrs[3] = attribute.String("http.request.method", http.MethodPost)
		if it.callID != "" {
			attrs = append(attrs, attribute.String("call_id", it.callID))
		}
		if kv, ok := telemetry.ServerAddressAttr(it.url); ok {
			attrs = append(attrs, kv)
		}
		span.SetAttributes(attrs...)
	}
	return ctx, span
}

// send makes one signed attempt and returns the HTTP status. parent carries the attempt's
// span; its cancellation is the delivery's (lifetime).
func (d *Dispatcher) send(parent context.Context, it *item, c Consumer, attempt int) (int, error) {
	ctx, cancel := context.WithTimeout(parent, d.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, it.url, bytes.NewReader(it.body))
	if err != nil {
		return 0, fmt.Errorf("%w: %w", errBadRequest, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", d.ua)
	req.Header.Set(HeaderEvent, string(it.event))
	req.Header.Set(HeaderEventID, it.eventID)
	req.Header.Set(HeaderDeliveryAttempt, strconv.Itoa(attempt))
	signing.SetHeaders(req.Header, c.secrets(), http.MethodPost, it.url, string(c.ID), d.clock.Now(), it.body)
	resp, err := d.client.Do(req) //nolint:gosec // G704: URL is operator-configured or checked against the consumer's allowed prefixes (ADR 0022)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseDrain))
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// dropped reports a drop and returns its outcome.
func (d *Dispatcher) dropped(info Delivery, reason DropReason, err error) Result {
	d.drop(info, reason, err)
	return Result{Delivery: info, Reason: reason}
}

func (d *Dispatcher) drop(info Delivery, reason DropReason, err error) {
	d.stats.dropped.Add(1)
	if d.obs != nil {
		d.obs.Dropped(info, reason)
	}
	attrs := append(info.logAttrs(), "reason", reason, "attempts", info.Attempt, "http_status", info.HTTPStatus)
	if err != nil {
		attrs = append(attrs, "error", redactURL(err).Error())
	}
	d.log.Warn("callback dropped", attrs...)
}

// redactURL strips the URL from a *url.Error: consumer URLs may carry tokens.
func redactURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("%s: %w", ue.Op, ue.Err)
	}
	return err
}
