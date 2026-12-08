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

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/signing"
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
	DefaultMaxPending     = 100_000
	maxResponseDrain      = 64 << 10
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
	// MaxPending bounds the events queued across all calls; beyond it Emit drops
	// (default 100 000).
	MaxPending int
	Clock      Clock
	// Rand returns a value in [0, 1) for back-off jitter.
	Rand      func() float64
	Observer  Observer
	Logger    *slog.Logger
	UserAgent string
}

// CallConfig is the per-call routing state.
type CallConfig struct {
	// URLs are the per-call overrides from the dial request or the offer answer.
	URLs CallbackURLs
	// NextSequence, when positive, raises the call's next sequence number to at least
	// this value. Used for inbound calls after the offer (2) and for recording callbacks
	// produced from the spool after a restart (the stored next sequence).
	NextSequence int64
}

// Dispatcher delivers callbacks with one ordered queue per call and at most one request
// in flight per call. It is safe for concurrent use.
type Dispatcher struct {
	consumers Consumers
	client    *http.Client
	timeout   time.Duration
	retry     RetryPolicy
	maxPend   int
	clock     Clock
	rnd       func() float64
	obs       Observer
	log       *slog.Logger
	ua        string

	ctx    context.Context // cancelled to abort in-flight work at the end of Close
	cancel context.CancelFunc
	wg     sync.WaitGroup
	stats  counters

	mu      sync.Mutex
	calls   map[string]*callQueue
	pending int
	closed  bool
}

type callQueue struct {
	nextSeq int64
	urls    CallbackURLs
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
		maxPend:   opts.MaxPending,
		clock:     opts.Clock,
		rnd:       opts.Rand,
		obs:       opts.Observer,
		log:       opts.Logger,
		ua:        opts.UserAgent,
		calls:     map[string]*callQueue{},
	}
	if d.timeout <= 0 {
		d.timeout = DefaultRequestTimeout
	}
	if d.maxPend <= 0 {
		d.maxPend = DefaultMaxPending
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
	d.ctx, d.cancel = context.WithCancel(context.Background())
	return d, nil
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// BeginCall sets (or updates) a call's routing. It may be called before the first Emit,
// or again later (for example when an inbound offer answer brings callback URLs). Emit on
// a call that was never begun uses no per-call URLs and starts at sequence 1.
func (d *Dispatcher) BeginCall(callID string, cfg CallConfig) {
	d.mu.Lock()
	defer d.mu.Unlock()
	q := d.queueLocked(callID)
	q.urls = cfg.URLs
	q.ended = false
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
func (d *Dispatcher) Emit(ev Event) {
	h := ev.Header()
	d.mu.Lock()
	defer d.mu.Unlock()
	base := Delivery{Consumer: h.Consumer, Event: ev.Name(), CallID: h.CallID}
	switch {
	case h.CallID == "":
		d.drop(base, DropInvalidEvent, errNoCallID)
		return
	case d.closed:
		d.drop(base, DropClosed, nil)
		return
	case d.pending >= d.maxPend:
		d.drop(base, DropQueueFull, nil)
		return
	}
	c, ok := d.consumers.Consumer(h.Consumer)
	if !ok {
		d.drop(base, DropUnknownConsumer, nil)
		return
	}
	q := d.queueLocked(h.CallID)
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
		d.drop(base, DropInvalidEvent, err)
		return
	}
	target := ResolveURL(ev.Name(), q.urls, c.CallbackURL)
	if target == "" {
		d.drop(base, DropNoURL, nil)
		return
	}
	q.items = append(q.items, &item{
		consumer: h.Consumer, event: ev.Name(), callID: h.CallID, eventID: h.EventID,
		seq: h.Sequence, url: target, body: body, queuedAt: d.clock.Now(),
	})
	d.pending++
	d.stats.queued.Add(1)
	if !q.running {
		q.running = true
		d.wg.Add(1)
		go d.run(h.CallID, q)
	}
}

// Stats returns cumulative counters.
func (d *Dispatcher) Stats() Stats { return d.stats.snapshot() }

// Pending returns the number of events queued or in flight.
func (d *Dispatcher) Pending() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pending
}

// Close stops accepting events and waits until every queued event is delivered or
// abandoned, or until ctx is done. In the latter case in-flight requests and back-off
// waits are cancelled, the rest is dropped (DropShutdown) and ctx.Err() is returned.
func (d *Dispatcher) Close(ctx context.Context) error {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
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

// run delivers one call's queue in order, then exits when the queue is empty.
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

		d.deliver(it)

		d.mu.Lock()
		q.items[0] = nil
		q.items = q.items[1:]
		d.pending--
		d.mu.Unlock()
	}
}

// deliver makes attempts until it is delivered, dropped, expired or shut down.
func (d *Dispatcher) deliver(it *item) {
	info := Delivery{Consumer: it.consumer, Event: it.event, CallID: it.callID, EventID: it.eventID, Sequence: it.seq}
	start := d.clock.Now()
	deadline := start.Add(d.retry.MaxElapsed)
	for attempt := 1; ; attempt++ {
		if d.ctx.Err() != nil {
			d.drop(info, DropShutdown, nil)
			return
		}
		c, ok := d.consumers.Consumer(it.consumer)
		if !ok {
			d.drop(info, DropUnknownConsumer, nil)
			return
		}
		status, err := d.send(it, c, attempt)
		info.Attempt, info.HTTPStatus, info.Elapsed = attempt, status, d.clock.Now().Sub(it.queuedAt)
		if err != nil && d.ctx.Err() != nil {
			d.drop(info, DropShutdown, err)
			return
		}
		v, reason := classify(status, err)
		switch v {
		case verdictDelivered:
			d.stats.delivered.Add(1)
			if d.obs != nil {
				d.obs.Delivered(info)
			}
			return
		case verdictDrop:
			d.drop(info, DropReason(reason), err)
			return
		}
		delay := d.retry.Delay(attempt, d.rnd())
		if d.clock.Now().Add(delay).After(deadline) {
			d.drop(info, DropExpired, err)
			return
		}
		d.stats.retried.Add(1)
		if d.obs != nil {
			d.obs.Retried(info, reason)
		}
		d.log.Debug("callback retry", "consumer", it.consumer, "call_id", it.callID,
			"event", it.event, "attempt", attempt, "reason", reason, "delay", delay)
		if d.clock.Sleep(d.ctx, delay) != nil {
			d.drop(info, DropShutdown, nil)
			return
		}
	}
}

// send makes one signed attempt and returns the HTTP status.
func (d *Dispatcher) send(it *item, c Consumer, attempt int) (int, error) {
	ctx, cancel := context.WithTimeout(d.ctx, d.timeout)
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

func (d *Dispatcher) drop(info Delivery, reason DropReason, err error) {
	d.stats.dropped.Add(1)
	if d.obs != nil {
		d.obs.Dropped(info, reason)
	}
	attrs := []any{"consumer", info.Consumer, "call_id", info.CallID, "event", info.Event,
		"event_id", info.EventID, "sequence", info.Sequence, "reason", reason,
		"attempts", info.Attempt, "http_status", info.HTTPStatus}
	if err != nil {
		attrs = append(attrs, "err", redactURL(err).Error())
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
