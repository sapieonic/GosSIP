package session

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/limits"
	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/telemetry/adapters"
	"github.com/sapieonic/gossip/internal/trunks"
)

// Defaults for Config.
const (
	DefaultDialResponseTimeout = 4 * time.Second
	DefaultRingTimeout         = 45 * time.Second
	DefaultMaxDuration         = time.Hour
	DefaultRetention           = 24 * time.Hour
	DefaultGCInterval          = time.Minute
	DefaultMaxEndedPerConsumer = 200000
	DefaultTrunkDownRetryAfter = 30 * time.Second
	DefaultRecordingRetryAfter = 10 * time.Second
	DefaultOfferBudget         = 4 * time.Second
	DefaultDrainRetryAfter     = 60 * time.Second
	DefaultStreamReconnectMax  = 5
)

// Consumer is what the session needs to know about a consumer.
type Consumer struct {
	ID core.ConsumerID
	// Secrets are the consumer's signing secrets (one, or two while rotating), used to sign
	// the media socket upgrade.
	Secrets []core.Secret
	// InboundOfferURL is the default inbound offer URL (a DID's offer_url overrides it).
	InboundOfferURL string
	// Recording destination; an empty bucket means the consumer cannot record.
	RecordingBucket, RecordingPrefix, RecordingRegion string
	// RecordingBucketOwner is the account id expected to own RecordingBucket; it is
	// stored with each recording (empty: no expectation).
	RecordingBucketOwner string
}

// ConsumersFromConfig builds the consumer table from the edge configuration.
func ConsumersFromConfig(cs map[core.ConsumerID]config.Consumer) map[core.ConsumerID]Consumer {
	out := make(map[core.ConsumerID]Consumer, len(cs))
	for id, c := range cs {
		out[id] = Consumer{
			ID: id, Secrets: c.CallbackSecrets, InboundOfferURL: c.InboundOfferURL,
			RecordingBucket: c.RecordingBucket, RecordingPrefix: c.RecordingPrefix, RecordingRegion: c.RecordingRegion,
			RecordingBucketOwner: c.RecordingBucketOwner,
		}
	}
	return out
}

// Config configures a Manager. ExternalIP and Consumers are required.
type Config struct {
	// ExternalIP is written into the SDP offer (with the call's RTP port) and the Call-ID.
	ExternalIP netip.Addr
	Consumers  map[core.ConsumerID]Consumer

	// DialResponseTimeout bounds the wait for the first 1xx (default 4 s; config
	// GOSSIP_DIAL_RESPONSE_TIMEOUT).
	DialResponseTimeout time.Duration
	// DefaultRingTimeout and DefaultMaxDuration apply when the dial request has none
	// (45 s and 3600 s, the contract defaults).
	DefaultRingTimeout, DefaultMaxDuration time.Duration
	// NoRTPTimeout is the bridge's no-RTP timeout (0: media.DefaultNoRTPTimeout).
	NoRTPTimeout time.Duration
	// Retention keeps ended calls for GET (default 24 h; config GOSSIP_CALL_RETENTION);
	// GCInterval is how often they are swept (default 1 min).
	Retention, GCInterval time.Duration
	// MaxEndedPerConsumer caps the ended calls kept per consumer (default 200 000; config
	// GOSSIP_ENDED_CALLS_PER_CONSUMER): beyond it that consumer's oldest are dropped before
	// Retention, so a busy consumer bounds the memory it uses and never another's.
	MaxEndedPerConsumer int
	// TrunkDownRetryAfter is retry_after_s of trunk_down when the trunk's probe interval is
	// unknown (default 30 s).
	TrunkDownRetryAfter time.Duration
	// RecordingRetryAfter is retry_after_s of GET recording while it is not uploaded yet
	// (default 10 s).
	RecordingRetryAfter time.Duration
	// OfferBudget is how long after the INVITE the inbound offer may take (default 4 s;
	// config GOSSIP_OFFER_BUDGET).
	OfferBudget time.Duration
	// DrainRetryAfter is the Retry-After of the 503 to inbound INVITEs while draining
	// (default 60 s).
	DrainRetryAfter time.Duration
	// StreamReconnectWindow is how long the edge keeps redialling stream_url after the
	// media socket drops mid-call before it ends the call completed/stream_lost (ADR 0027;
	// config GOSSIP_STREAM_RECONNECT_WINDOW, default 10 s there). 0 disables reconnect: a
	// drop ends the call at once.
	StreamReconnectWindow time.Duration
	// StreamReconnectMax caps the reconnects of one call (default 5); the drop after the
	// last one ends the call at once.
	StreamReconnectMax int
	// AllowInsecureURLs allows ws:// stream URLs (local development only).
	AllowInsecureURLs bool
	// WSHTTPClient performs the media socket upgrade; nil is a plain client.
	WSHTTPClient *http.Client
}

func (c *Config) withDefaults() {
	set := func(d *time.Duration, def time.Duration) {
		if *d <= 0 {
			*d = def
		}
	}
	set(&c.DialResponseTimeout, DefaultDialResponseTimeout)
	set(&c.DefaultRingTimeout, DefaultRingTimeout)
	set(&c.DefaultMaxDuration, DefaultMaxDuration)
	set(&c.Retention, DefaultRetention)
	set(&c.GCInterval, DefaultGCInterval)
	set(&c.TrunkDownRetryAfter, DefaultTrunkDownRetryAfter)
	set(&c.RecordingRetryAfter, DefaultRecordingRetryAfter)
	set(&c.OfferBudget, DefaultOfferBudget)
	set(&c.DrainRetryAfter, DefaultDrainRetryAfter)
	if c.MaxEndedPerConsumer <= 0 {
		c.MaxEndedPerConsumer = DefaultMaxEndedPerConsumer
	}
	if c.StreamReconnectMax <= 0 {
		c.StreamReconnectMax = DefaultStreamReconnectMax
	}
	if c.StreamReconnectWindow < 0 {
		c.StreamReconnectWindow = 0
	}
}

// Deps are the Manager's building blocks. Trunks, Limits, UAC, Streams, Sockets, Bridges
// and Callbacks are required; Recorders, Uploads and Presigner are needed for recording
// (without Recorders no consumer can record).
type Deps struct {
	Trunks    TrunkSource
	Limits    Limiter
	UAC       UAC
	Streams   StreamAllocator
	Sockets   SocketDialer
	Bridges   BridgeFactory
	Callbacks CallbackSink

	Recorders RecorderStarter
	Uploads   UploadQueue
	Presigner Presigner
	// Journal, if set, keeps every answered call's dialog for crash recovery (ADR 0030).
	Journal DialogJournal

	// Inbound calls: Offers is required for AcceptInbound; Clips (fallback clips) and URLs
	// (stream_url allowlist; nil refuses every inbound stream_url) are optional.
	Offers OfferClient
	Clips  ClipSource
	URLs   URLChecker

	// Metrics may be nil.
	Metrics *telemetry.Metrics
	// TracerProvider makes the call spans (ADR 0034); nil means no tracing.
	TracerProvider trace.TracerProvider
	// Clock defaults to SystemClock().
	Clock Clock
	// Logger defaults to a discarding logger.
	Logger *slog.Logger
}

// DialRequest is an outbound call request (CallCreateRequest), already validated against
// the schema and the consumer's URL allowlist.
type DialRequest struct {
	To, From     string // E.164
	TrunkID      string
	StreamURL    string
	StreamParams map[string]string
	CallbackURLs callbacks.CallbackURLs
	// RingTimeout and MaxDuration of 0 use the configured defaults.
	RingTimeout, MaxDuration time.Duration
	Record                   bool
	ClientRef                *string
}

// Manager runs calls: one actor goroutine per call (ADR 0020), a registry of live calls, a
// store of compact ended-call records kept for Retention (at most MaxEndedPerConsumer per
// consumer), and drain mode (ADR 0013). It is safe for concurrent use.
type Manager struct {
	cfg    Config
	d      Deps
	log    *slog.Logger
	clock  Clock
	tracer trace.Tracer

	mu      sync.RWMutex
	calls   map[string]*entry // live calls
	ended   *endedStore
	live    int
	idle    chan struct{} // closed while no call is live
	drain   *drainState
	gcTimer Timer
	closed  bool

	bg sync.WaitGroup // socket stops
}

// entry is one live call in the registry. view and actor are guarded by mu; when the call
// ends, retire replaces the entry with an endedCall and sets actor to nil (for holders of
// the entry that raced with the end).
type entry struct {
	id       string
	consumer core.ConsumerID

	mu    sync.Mutex
	view  CallView
	actor *call
}

func (e *entry) snapshot() (CallView, *call) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.view.clone(), e.actor
}

// New returns a Manager. Call Close when done (after draining).
func New(cfg Config, d Deps) (*Manager, error) {
	cfg.withDefaults()
	var errs []error
	if !cfg.ExternalIP.IsValid() {
		errs = append(errs, errors.New("session: Config.ExternalIP is required"))
	}
	if d.Trunks == nil || d.Limits == nil || d.UAC == nil || d.Streams == nil || d.Sockets == nil ||
		d.Bridges == nil || d.Callbacks == nil {
		errs = append(errs, errors.New("session: Deps.Trunks, Limits, UAC, Streams, Sockets, Bridges and Callbacks are required"))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	if d.Clock == nil {
		d.Clock = SystemClock()
	}
	if d.Logger == nil {
		d.Logger = slog.New(slog.DiscardHandler)
	}
	idle := make(chan struct{})
	close(idle)
	m := &Manager{
		cfg: cfg, d: d, log: d.Logger.With("component", "session"), clock: d.Clock, tracer: telemetry.Tracer(d.TracerProvider),
		calls: map[string]*entry{}, ended: newEndedStore(cfg.MaxEndedPerConsumer), idle: idle,
	}
	m.mu.Lock()
	m.scheduleGC()
	m.mu.Unlock()
	return m, nil
}

// Close stops the retention sweeper and waits for background work (socket stops). It does
// not end live calls: drain first.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	stopTimer(&m.gcTimer)
	if m.drain != nil {
		stopTimer(&m.drain.timer)
	}
	m.mu.Unlock()
	m.bg.Wait()
}

func newCallID() string   { return "call_" + core.NewULID() }
func newStreamID() string { return "str_" + core.NewULID() }

// lookup returns the consumer's call and its actor (nil once ended); another consumer's
// call is not found (ADR 0019), nor is one that ended Retention ago or was evicted.
func (m *Manager) lookup(c core.ConsumerID, id string) (CallView, *call, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if e, ok := m.calls[id]; ok {
		if e.consumer != c {
			return CallView{}, nil, false
		}
		v, act := e.snapshot()
		return v, act, true
	}
	ec, ok := m.ended.get(c, id)
	if !ok || m.clock.Now().Sub(ec.storedAt) >= m.cfg.Retention {
		return CallView{}, nil, false
	}
	return ec.view.clone(), nil, true
}

// Get returns a live call, or one that ended less than Retention ago (and was not evicted
// by the consumer's MaxEndedPerConsumer).
func (m *Manager) Get(c core.ConsumerID, id string) (CallView, bool) {
	v, _, ok := m.lookup(c, id)
	return v, ok
}

// Active returns the number of live calls.
func (m *Manager) Active() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.live
}

// WaitIdle blocks until no call is live or ctx is done.
func (m *Manager) WaitIdle(ctx context.Context) error {
	for {
		m.mu.RLock()
		idle, live := m.idle, m.live
		m.mu.RUnlock()
		if live == 0 {
			return nil
		}
		select {
		case <-idle:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Hangup ends a call: CANCEL before answer, BYE after (DELETE /v1/calls/{id}). It returns
// the call in state ending; a call already ending is returned again; an ended call is not
// found ("already gone").
func (m *Manager) Hangup(c core.ConsumerID, id string) (CallView, error) {
	return m.end(c, id, false)
}

// EndFailed ends a call like Hangup, but with internal_error, ended by the system: the edge
// placed the call and then failed to tell the consumer so (ADR 0046).
func (m *Manager) EndFailed(c core.ConsumerID, id string) error {
	_, err := m.end(c, id, true)
	return err
}

func (m *Manager) end(c core.ConsumerID, id string, failed bool) (CallView, error) {
	_, act, _ := m.lookup(c, id)
	if act == nil {
		return CallView{}, notFound("call", id)
	}
	reply := make(chan CallView, 1)
	if !act.post(hangupReq{reply: reply, failed: failed}) {
		return CallView{}, notFound("call", id)
	}
	select {
	case v := <-reply:
		return v, nil
	case <-act.done:
		select {
		case v := <-reply:
			return v, nil
		default:
			return CallView{}, notFound("call", id)
		}
	}
}

// StartRecording turns recording on for a live call (POST /v1/calls/{id}/recording).
// started is true when recording was off. An ended (or ending) call gives conflict, as
// does a consumer without a recording bucket.
func (m *Manager) StartRecording(c core.ConsumerID, id string) (RecordingView, bool, error) {
	_, act, ok := m.lookup(c, id)
	if !ok {
		return RecordingView{}, false, notFound("call", id)
	}
	ended := &Error{Code: core.ErrConflict, Message: "the call has ended", Details: map[string]any{"state": string(core.StateEnded)}}
	if act == nil {
		return RecordingView{}, false, ended
	}
	reply := make(chan recordResp, 1)
	if !act.post(recordReq{reply: reply}) {
		return RecordingView{}, false, ended
	}
	select {
	case r := <-reply:
		return r.view, r.started, r.err
	case <-act.done:
		select {
		case r := <-reply:
			return r.view, r.started, r.err
		default:
			return RecordingView{}, false, ended
		}
	}
}

// RecordingURL returns a presigned GET URL for the call's uploaded recording
// (GET /v1/calls/{id}/recording): not_found when the call is unknown or was never
// recorded, conflict with details.recording_status while it is not uploaded.
func (m *Manager) RecordingURL(ctx context.Context, c core.ConsumerID, id string) (string, error) {
	v, _, ok := m.lookup(c, id)
	if !ok {
		return "", notFound("recording", id)
	}
	r := v.Recording
	if r == nil {
		return "", notFound("recording", id)
	}
	switch r.Status {
	case RecordingUploaded:
		if m.d.Presigner == nil {
			return "", internalError("no presigner configured", nil)
		}
		u, err := m.d.Presigner.Presign(ctx, recordingLocation(r))
		if err != nil {
			return "", internalError("presigning recording", err)
		}
		return u, nil
	case RecordingFailed:
		return "", &Error{Code: core.ErrConflict, Message: "recording failed and will not be uploaded",
			Details: map[string]any{"recording_status": string(r.Status)}}
	}
	return "", &Error{Code: core.ErrConflict, Message: "recording is not uploaded yet",
		RetryAfterS: secondsCeil(m.cfg.RecordingRetryAfter),
		Details:     map[string]any{"recording_status": string(r.Status)}}
}

// register adds a new live call, unless the edge is draining.
func (m *Manager) register(e *entry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.drain != nil {
		return m.drainingErrorLocked()
	}
	m.calls[e.id] = e
	if m.live == 0 {
		m.idle = make(chan struct{})
	}
	m.live++
	return nil
}

// retire replaces a live call that has ended with its compact ended record, kept for
// Retention, and counts it no longer live. The view is read here, under m.mu, so a
// recording status set concurrently (setRecordingStatus) is not lost.
func (m *Manager) retire(e *entry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e.mu.Lock()
	v := e.view.clone()
	e.actor = nil
	e.mu.Unlock()
	delete(m.calls, e.id)
	if n := m.ended.add(v, m.clock.Now()); n > 0 {
		m.log.Debug("ended-call cap reached; dropped the consumer's oldest ended calls",
			"consumer", string(e.consumer), "dropped", n)
	}
	m.liveDownLocked()
}

// forget removes a registered call that never started. Unlike retire it keeps no record:
// nobody was told of the call, and its view would show a live call for as long as it was kept.
func (m *Manager) forget(e *entry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.calls, e.id)
	m.liveDownLocked()
}

// liveDownLocked counts one live call less. m.mu must be held.
func (m *Manager) liveDownLocked() {
	m.live--
	if m.live == 0 {
		close(m.idle)
	}
}

// liveCalls returns the actors of live calls.
func (m *Manager) liveCalls() []*call {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*call, 0, len(m.calls))
	for _, e := range m.calls {
		if _, act := e.snapshot(); act != nil {
			out = append(out, act)
		}
	}
	return out
}

// scheduleGC arms the retention sweeper. m.mu must be held.
func (m *Manager) scheduleGC() {
	if m.closed {
		return
	}
	m.gcTimer = m.clock.AfterFunc(m.cfg.GCInterval, m.gc)
}

// gc drops ended calls older than Retention.
func (m *Manager) gc() {
	m.sweep(m.clock.Now())
	m.mu.Lock()
	m.scheduleGC()
	m.mu.Unlock()
}

// sweepBatch bounds how many ended calls one hold of m.mu removes, so a large expiry does
// not block Dial and Get for long.
const sweepBatch = 1024

// sweep removes the ended calls stored Retention or more before now, oldest first, taking
// m.mu once per batch. It returns how many records it looked at: the number removed plus
// at most one per batch, never the number kept.
func (m *Manager) sweep(now time.Time) (examined int) {
	cutoff := now.Add(-m.cfg.Retention)
	for {
		m.mu.Lock()
		n, more := m.ended.expire(cutoff, sweepBatch)
		m.mu.Unlock()
		examined += n
		if !more {
			return examined
		}
	}
}

// goBG runs f in a tracked goroutine.
func (m *Manager) goBG(f func()) {
	m.bg.Add(1)
	go func() {
		defer m.bg.Done()
		f()
	}()
}

func secondsCeil(d time.Duration) int {
	s := int((d + time.Second - 1) / time.Second)
	return max(s, 1)
}

// trunkDownRetry is retry_after_s of trunk_down: the trunk's probe interval.
func (m *Manager) trunkDownRetry(key core.TrunkKey) int {
	if t, ok := m.d.Trunks.Get(key.Consumer, key.ID); ok && t.Options.IntervalS > 0 {
		return t.Options.IntervalS
	}
	return secondsCeil(m.cfg.TrunkDownRetryAfter)
}

// unstarted holds what a call took before its actor runs and owns it. Dial and AcceptInbound
// defer release, so that a refusal, or a panic in between (contained by the control server or
// the inbound router, which answer 500), gives everything back: otherwise a request that trips
// a bug there at line rate would use up the channel pool, and the inbound unconfirmed-call cap,
// until a restart (review D5, ADR 0042).
type unstarted struct {
	m          *Manager
	lease      limits.Lease
	stream     MediaStream // nil until allocated
	call       *call       // nil until made; it then holds the lease and the stream
	registered bool
	handedOver bool   // the actor owns the lease, the ports and the registry entry
	result     string // the call span's result when released here
}

func (u *unstarted) release() {
	if u.handedOver { // guard:M55 a panic before the actor owns them releases the lease and ports
		return
	}
	switch {
	case u.call != nil:
		u.call.releaseResources(u.result)
	default:
		if u.stream != nil {
			_ = u.stream.Close()
		}
		u.lease.Release()
	}
	if u.registered {
		u.m.forget(u.call.e)
	}
}

// ProblemNumberNotDialable is details.problem of a dial whose to or from the trunk's
// number_format would turn into another number (400 invalid_request, ADR 0037).
const ProblemNumberNotDialable = "number_not_dialable_on_trunk"

// Dial places an outbound call and returns at the first 1xx (the call in state
// core.StateDialing or core.StateRinging), with a typed error for a failure before the INVITE (not_found for the trunk,
// invalid_request for a number the trunk cannot carry unchanged, destination_not_allowed, draining, trunk_down, limits errors), or with a *Pre1xxFailure
// for an attempt that ended before any 1xx. It bounds its own wait (DialResponseTimeout).
func (m *Manager) Dial(ctx context.Context, c core.ConsumerID, req DialRequest) (CallView, error) {
	cons, ok := m.cfg.Consumers[c]
	if !ok {
		return CallView{}, internalError("unknown consumer "+string(c), nil)
	}
	if req.Record && (cons.RecordingBucket == "" || m.d.Recorders == nil) {
		return CallView{}, &Error{Code: core.ErrInvalidRequest, Message: "recording is not configured for this consumer",
			Details: map[string]any{"field": "record", "problem": "no_recording_bucket"}}
	}
	key := core.TrunkKey{Consumer: c, ID: req.TrunkID}
	tgt, ok := m.d.Trunks.Target(key)
	if !ok {
		return CallView{}, notFound("trunk", req.TrunkID)
	}
	// The allowlists below match E.164 strings; they hold for what the carrier dials only
	// when the trunk's number format carries the number unchanged (ADR 0037).
	for _, n := range [...]struct{ field, number string }{{"to", req.To}, {"from", req.From}} {
		if !tgt.Dialable(n.number) {
			return CallView{}, &Error{Code: core.ErrInvalidRequest,
				Message: n.field + " cannot be written in this trunk's number_format without changing the number",
				Details: map[string]any{"field": n.field, "problem": ProblemNumberNotDialable}}
		}
	}
	if !tgt.DestinationAllowed(req.To) {
		return CallView{}, &Error{Code: core.ErrDestinationNotAllowed, Message: "destination is not allowed on this trunk",
			Details: map[string]any{"number": req.To, "allowed_prefixes": append([]string{}, tgt.AllowedPrefixes...)}}
	}
	if !tgt.CallerIDAllowed(req.From) {
		return CallView{}, &Error{Code: core.ErrInvalidRequest, Message: "caller id is not allowed on this trunk",
			Details: map[string]any{"field": "from", "problem": "caller_id_not_allowed"}}
	}
	if err := m.drainingError(); err != nil {
		return CallView{}, err
	}
	switch err := m.d.Trunks.Dialable(key); {
	case errors.Is(err, trunks.ErrTrunkDown):
		m.d.Metrics.LimitRefusal(string(c), telemetry.LimitTrunkDown)
		return CallView{}, &Error{Code: core.ErrTrunkDown, Message: "trunk is down after failed OPTIONS probes",
			RetryAfterS: m.trunkDownRetry(key), Details: map[string]any{"trunk_id": req.TrunkID}}
	case errors.Is(err, trunks.ErrNotFound):
		return CallView{}, notFound("trunk", req.TrunkID)
	case err != nil:
		return CallView{}, internalError("trunk check", err)
	}
	lease, err := m.d.Limits.AcquireOutbound(ctx, c, tgt.Limits())
	if err != nil {
		if adapters.LimitRefusal(m.d.Metrics, c, err) {
			return CallView{}, err
		}
		return CallView{}, internalError("acquiring channel", err)
	}
	u := unstarted{m: m, lease: lease, result: "internal_error"}
	defer u.release()
	stream, err := m.d.Streams.Allocate()
	if err != nil {
		if l, ok := resourceLimit(err); ok {
			m.d.Metrics.LimitRefusal(string(c), string(l))
			m.log.Warn("outbound call refused: out of resources", "consumer", string(c), "limit", string(l), "error", err)
			return CallView{}, capacityError(l, err)
		}
		return CallView{}, internalError("allocating RTP ports", err)
	}
	u.stream = stream
	cl := m.newCall(ctx, core.DirectionOutbound, cons, req, tgt, lease, stream)
	u.call = cl
	if err := m.register(cl.e); err != nil {
		u.result = "draining"
		return CallView{}, err
	}
	u.registered = true
	m.d.Metrics.CallsActive(string(c), string(core.DirectionOutbound), 1)
	u.handedOver = true
	go cl.run()
	r := <-cl.dialReply
	return r.view, r.err
}
