package session

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/core"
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
	DefaultTrunkDownRetryAfter = 30 * time.Second
	DefaultRecordingRetryAfter = 10 * time.Second
	DefaultOfferBudget         = 4 * time.Second
	DefaultDrainRetryAfter     = 60 * time.Second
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
}

// ConsumersFromConfig builds the consumer table from the edge configuration.
func ConsumersFromConfig(cs map[core.ConsumerID]config.Consumer) map[core.ConsumerID]Consumer {
	out := make(map[core.ConsumerID]Consumer, len(cs))
	for id, c := range cs {
		out[id] = Consumer{
			ID: id, Secrets: c.CallbackSecrets, InboundOfferURL: c.InboundOfferURL,
			RecordingBucket: c.RecordingBucket, RecordingPrefix: c.RecordingPrefix, RecordingRegion: c.RecordingRegion,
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
	// Retention keeps ended calls for GET (default 24 h); GCInterval is how often they are
	// swept (default 1 min).
	Retention, GCInterval time.Duration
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

	// Inbound calls: Offers is required for AcceptInbound; Clips (fallback clips) and URLs
	// (stream_url allowlist; nil refuses every inbound stream_url) are optional.
	Offers OfferClient
	Clips  ClipSource
	URLs   URLChecker

	// Metrics may be nil.
	Metrics *telemetry.Metrics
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

// Manager runs calls: one actor goroutine per call (ADR 0020), a registry of live calls and
// of ended ones for Retention, and drain mode (ADR 0013). It is safe for concurrent use.
type Manager struct {
	cfg   Config
	d     Deps
	log   *slog.Logger
	clock Clock

	mu      sync.RWMutex
	calls   map[string]*entry
	live    int
	idle    chan struct{} // closed while no call is live
	drain   *drainState
	gcTimer Timer
	closed  bool

	bg sync.WaitGroup // socket stops
}

// entry is one call in the registry. view is guarded by mu; actor is nil once the call
// has ended.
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
		cfg: cfg, d: d, log: d.Logger.With("component", "session"), clock: d.Clock,
		calls: map[string]*entry{}, idle: idle,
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

func newCallID() string   { return "call_" + ulid.Make().String() }
func newStreamID() string { return "str_" + ulid.Make().String() }

// lookup returns the consumer's call; another consumer's call is not found (ADR 0019).
func (m *Manager) lookup(c core.ConsumerID, id string) *entry {
	m.mu.RLock()
	defer m.mu.RUnlock()
	e, ok := m.calls[id]
	if !ok || e.consumer != c {
		return nil
	}
	return e
}

// Get returns a live call, or one that ended less than Retention ago.
func (m *Manager) Get(c core.ConsumerID, id string) (CallView, bool) {
	e := m.lookup(c, id)
	if e == nil {
		return CallView{}, false
	}
	v, _ := e.snapshot()
	return v, true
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
	e := m.lookup(c, id)
	if e == nil {
		return CallView{}, notFound("call", id)
	}
	_, act := e.snapshot()
	if act == nil {
		return CallView{}, notFound("call", id)
	}
	reply := make(chan CallView, 1)
	if !act.post(hangupReq{reply: reply}) {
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
	e := m.lookup(c, id)
	if e == nil {
		return RecordingView{}, false, notFound("call", id)
	}
	_, act := e.snapshot()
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
	e := m.lookup(c, id)
	if e == nil {
		return "", notFound("recording", id)
	}
	v, _ := e.snapshot()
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

// ended marks a call ended: it stays in the registry for Retention.
func (m *Manager) ended() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.live--
	if m.live == 0 {
		close(m.idle)
	}
}

// liveCalls returns the actors of live calls.
func (m *Manager) liveCalls() []*call {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*call, 0, m.live)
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

func (m *Manager) sweep(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, e := range m.calls {
		v, act := e.snapshot()
		if act == nil && v.Ended() && now.Sub(v.EndedAt) >= m.cfg.Retention {
			delete(m.calls, id)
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

// Dial places an outbound call and returns at the first 1xx (the call in state
// core.StateDialing or core.StateRinging), with a typed error for a failure before the INVITE (not_found for the trunk,
// destination_not_allowed, draining, trunk_down, limits errors), or with a *Pre1xxFailure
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
	if !tgt.DestinationAllowed(req.To) {
		return CallView{}, &Error{Code: core.ErrDestinationNotAllowed, Message: "destination is not allowed on this trunk",
			Details: map[string]any{"number": req.To, "allowed_prefixes": append([]string{}, tgt.AllowedPrefixes...)}}
	}
	if err := m.drainingError(); err != nil {
		return CallView{}, err
	}
	switch err := m.d.Trunks.Dialable(key); {
	case errors.Is(err, trunks.ErrTrunkDown):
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
	stream, err := m.d.Streams.Allocate()
	if err != nil {
		lease.Release()
		return CallView{}, internalError("allocating RTP ports", err)
	}
	cl := m.newCall(cons, req, tgt, lease, stream)
	if err := m.register(cl.e); err != nil {
		cl.releaseResources()
		return CallView{}, err
	}
	m.d.Metrics.CallsActive(string(c), string(core.DirectionOutbound), 1)
	go cl.run()
	r := <-cl.dialReply
	return r.view, r.err
}
