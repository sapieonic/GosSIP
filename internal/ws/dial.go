package ws

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/coder/websocket"
	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/signing"
	"github.com/sapieonic/gossip/internal/telemetry"
)

// Subprotocol is the WebSocket sub-protocol the edge offers (api/asyncapi.yaml). An upgrade
// response without a sub-protocol is accepted too.
const Subprotocol = "gossip.media.v1"

// HeaderCallID carries the call id on the upgrade request. It is not signed.
const HeaderCallID = "X-Gossip-Call-Id"

// Defaults from api/asyncapi.yaml and ADR 0025.
const (
	DefaultDialTimeout  = 3 * time.Second
	DefaultPingInterval = 5 * time.Second
	DefaultPongTimeout  = 10 * time.Second
	DefaultWriteTimeout = 5 * time.Second
	DefaultStopTimeout  = 2 * time.Second
	DefaultMediaQueue   = 50  // 1 s of 20 ms frames
	DefaultControlQueue = 512 // control frames are rare; overflowing this fails the socket
	DefaultRecvBuffer   = 64
	// ReadLimit is the largest message accepted from the consumer. A larger message makes the
	// library close the socket with 1009 (message too big).
	ReadLimit = 64 << 10
)

// Hooks are optional callbacks for metrics. They run on the goroutine that observed the
// event (Send's caller or the reader) and must not block.
type Hooks struct {
	// OnDropped is called with the number of media frames dropped because the queue was full
	// (sip_media_ws_dropped_frames_total{direction="to_consumer"}).
	OnDropped func(n int)
	// OnInvalid is called for every consumer frame dropped as invalid, including binary
	// messages (sip_media_ws_invalid_frames_total).
	OnInvalid func(reason InvalidReason)
}

// Options configure Dial. Consumer and Secrets are required.
type Options struct {
	// Consumer is the consumer id put in X-Gossip-Consumer and signed.
	Consumer string
	// Secrets are the consumer's signing secrets: one, or two while rotating (oldest first).
	Secrets []core.Secret
	// CallID is sent in X-Gossip-Call-Id (not signed). Optional.
	CallID string
	// AllowInsecureURLs permits ws:// URLs (local development only); otherwise only wss://.
	AllowInsecureURLs bool
	// HTTPClient performs the upgrade, for example with an SSRF-safe dialler. Nil means a
	// plain client. Its redirect policy is replaced: redirects are never followed.
	HTTPClient *http.Client
	// Logger receives debug and warning logs; nil discards them.
	Logger *slog.Logger
	// Now is the clock for the signature timestamp; nil means time.Now.
	Now func() time.Time
	// Hooks for metrics.
	Hooks Hooks
	// TracerProvider makes a media_ws.connect client span per upgrade (ADR 0034), a child
	// of Dial's ctx; nil means no tracing. The upgrade request carries the span in its
	// context, so an HTTPClient whose transport injects traceparent sends it.
	TracerProvider trace.TracerProvider
	// Tracer, when set, is TracerProvider's tracer, looked up once by the caller rather
	// than on every dial. It is used only when TracerProvider is set.
	Tracer trace.Tracer
	// Reconnect marks a dial after the socket was lost (ADR 0027), for the span.
	Reconnect bool

	// Timings and sizes; zero means the default.
	DialTimeout  time.Duration // whole upgrade, including connect (3 s)
	PingInterval time.Duration // between pings (5 s)
	PongTimeout  time.Duration // a ping without pong for this long fails the socket (10 s)
	WriteTimeout time.Duration // a single write blocked this long fails the socket (5 s)
	StopTimeout  time.Duration // Stop waits at most this long for stop and close (2 s)
	MediaQueue   int           // media frames queued before dropping the oldest (50)
	ControlQueue int           // control frames queued before the socket fails (512)
	RecvBuffer   int           // capacity of the Recv channel (64)

	// testHook, when set by a test in this package, runs in the writer and the pinger
	// each time they wake, to inject a panic.
	testHook func(loop string)
}

// tracer is the tracer of the media_ws.connect span: nil without a TracerProvider.
func (o *Options) tracer() trace.Tracer {
	switch {
	case o.TracerProvider == nil:
		return nil
	case o.Tracer != nil:
		return o.Tracer
	}
	return telemetry.Tracer(o.TracerProvider)
}

func (o Options) withDefaults() Options {
	setDur := func(d *time.Duration, def time.Duration) {
		if *d <= 0 {
			*d = def
		}
	}
	setInt := func(n *int, def int) {
		if *n <= 0 {
			*n = def
		}
	}
	setDur(&o.DialTimeout, DefaultDialTimeout)
	setDur(&o.PingInterval, DefaultPingInterval)
	setDur(&o.PongTimeout, DefaultPongTimeout)
	setDur(&o.WriteTimeout, DefaultWriteTimeout)
	setDur(&o.StopTimeout, DefaultStopTimeout)
	setInt(&o.MediaQueue, DefaultMediaQueue)
	setInt(&o.ControlQueue, DefaultControlQueue)
	setInt(&o.RecvBuffer, DefaultRecvBuffer)
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return o
}

// Dial opens the media socket at streamURL: a signed GET upgrade (api/signing.md §6) with the
// full URL and an empty body, offering Subprotocol, within DialTimeout and without following
// redirects. Every failure is returned wrapped in ErrUnavailable; no error text carries the
// URL's query, fragment or userinfo (they often hold tokens). ctx bounds only the
// upgrade; the returned Conn lives until it is stopped or fails.
func Dial(ctx context.Context, streamURL string, opts Options) (*Conn, error) {
	ctx, span := startConnectSpan(ctx, opts.tracer(), streamURL, opts)
	c, err := dial(ctx, streamURL, opts)
	endConnectSpan(span, err)
	if err != nil {
		return nil, scrubError(err, streamURL)
	}
	return c, nil
}

func dial(ctx context.Context, streamURL string, opts Options) (*Conn, error) {
	opts = opts.withDefaults()
	if err := checkURL(streamURL, opts.AllowInsecureURLs); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if opts.Consumer == "" || len(opts.Secrets) == 0 {
		return nil, fmt.Errorf("%w: consumer and secrets are required", ErrUnavailable)
	}

	secrets := make([]string, len(opts.Secrets))
	for i, s := range opts.Secrets {
		secrets[i] = s.Reveal()
	}
	h := http.Header{}
	signing.SetHeaders(h, secrets, http.MethodGet, streamURL, opts.Consumer, opts.Now(), nil)
	if opts.CallID != "" {
		h.Set(HeaderCallID, opts.CallID)
	}

	client := &http.Client{}
	if opts.HTTPClient != nil {
		cp := *opts.HTTPClient
		client = &cp
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	dctx, cancel := context.WithTimeout(ctx, opts.DialTimeout)
	defer cancel()
	//nolint:bodyclose // the library closes or replaces the body itself (see websocket.Dial)
	ws, resp, err := websocket.Dial(dctx, streamURL, &websocket.DialOptions{
		HTTPClient:      client,
		HTTPHeader:      h,
		Subprotocols:    []string{Subprotocol},
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		if resp != nil && errors.Is(err, websocket.ErrBadStatus) {
			err = &UpgradeError{StatusCode: resp.StatusCode, Err: err}
		}
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	opts.Logger.Debug("media socket open", "call_id", opts.CallID, "subprotocol", ws.Subprotocol())
	return newConn(ws, opts), nil //nolint:contextcheck // the socket outlives the dial context on purpose
}

// UpgradeError is the cause of ErrUnavailable when the consumer answered the upgrade with a
// status other than 101 (for example 401 from the signature check, 404, or a redirect).
type UpgradeError struct {
	StatusCode int
	Err        error
}

func (e *UpgradeError) Error() string {
	return fmt.Sprintf("upgrade refused with status %d: %v", e.StatusCode, e.Err)
}

func (e *UpgradeError) Unwrap() error { return e.Err }

// checkURL accepts wss:// URLs with a host, and ws:// ones when allowInsecure is set.
func checkURL(raw string, allowInsecure bool) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid stream_url: %w", err)
	}
	switch u.Scheme {
	case "wss":
	case "ws":
		if !allowInsecure {
			return errors.New("ws:// stream_url not allowed")
		}
	default:
		return fmt.Errorf("stream_url scheme %q not allowed", u.Scheme)
	}
	if u.Host == "" || u.Hostname() == "" {
		return errors.New("stream_url has no host")
	}
	if u.User != nil {
		return errors.New("stream_url must not carry credentials")
	}
	return nil
}
