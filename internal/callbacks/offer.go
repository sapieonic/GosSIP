package callbacks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/signing"
	"github.com/sapieonic/gossip/internal/telemetry"
)

// Offer defaults.
const (
	// DefaultOfferBudget applies when the caller's context has no deadline.
	DefaultOfferBudget = 4 * time.Second
	// DefaultOfferMaxBody bounds the answer body.
	DefaultOfferMaxBody = 64 << 10
	// DefaultRejectStatus is the SIP status of a reject answer without sip_status.
	DefaultRejectStatus = 603
	offerResponseSchema = "inbound-offer-response.json"
	contentTypeJSON     = "application/json"
)

// OfferClient posts an inbound offer and returns the consumer's answer.
type OfferClient interface {
	Offer(ctx context.Context, c Consumer, url string, ev *InboundOffer) (OfferAnswer, OfferStats, error)
}

// OfferAnswer is a valid consumer answer (inbound-offer-response.json).
type OfferAnswer struct {
	Action       OfferAction       `json:"action"`
	StreamURL    string            `json:"stream_url,omitempty"`
	StreamParams map[string]string `json:"stream_params,omitempty"`
	// MaxDurationS is 0 when the consumer left it to the edge default.
	MaxDurationS int          `json:"max_duration_s,omitempty"`
	Record       bool         `json:"record,omitempty"`
	ClientRef    *string      `json:"client_ref,omitempty"`
	CallbackURLs CallbackURLs `json:"callback_urls,omitzero"`
	// SIPStatus is the reject status; DefaultRejectStatus when the consumer omitted it.
	SIPStatus int `json:"sip_status,omitempty"`
}

// OfferStats are the timings of one offer.
type OfferStats struct {
	// SentAt is when the request was signed and sent.
	SentAt time.Time
	// Elapsed is the time from sending to the end of the response body (or to failure).
	Elapsed time.Duration
	// HTTPStatus is the response status, 0 when no response arrived.
	HTTPStatus int
	// Responded is true when a complete response arrived in time, whatever its status
	// and body: the inbound-status response_ms is null only on a timeout or a
	// connection failure.
	Responded bool
}

// Summary builds the inbound-status "offer" object from these stats and the answer (nil
// when there was no valid answer).
func (s OfferStats) Summary(ans *OfferAnswer) OfferSummary {
	var out OfferSummary
	if ans != nil {
		a := ans.Action
		out.Action = &a
	}
	if s.HTTPStatus != 0 {
		st := s.HTTPStatus
		out.HTTPStatus = &st
	}
	if s.Responded {
		ms := s.Elapsed.Milliseconds()
		out.ResponseMS = &ms
	}
	return out
}

// OfferErrorKind classifies offer failures.
type OfferErrorKind string

// Offer failure kinds.
const (
	OfferTimeout       OfferErrorKind = "timeout"
	OfferTransport     OfferErrorKind = "transport"
	OfferHTTPStatus    OfferErrorKind = "http_status"
	OfferInvalidAnswer OfferErrorKind = "invalid_answer"
	OfferBadRequest    OfferErrorKind = "bad_request"
)

// OfferError is returned for every offer that did not produce a valid answer in time. The
// caller falls back (clip or 480).
type OfferError struct {
	Kind       OfferErrorKind
	HTTPStatus int
	Err        error
}

func (e *OfferError) Error() string {
	msg := "callbacks: inbound offer failed: " + string(e.Kind)
	if e.HTTPStatus != 0 {
		msg += fmt.Sprintf(" (HTTP %d)", e.HTTPStatus)
	}
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

func (e *OfferError) Unwrap() error { return e.Err }

// OfferClientOptions configure an HTTPOfferClient. All fields are optional.
type OfferClientOptions struct {
	// HTTPClient is used for offers; its CheckRedirect is replaced so redirects are never
	// followed.
	HTTPClient *http.Client
	// Now is the clock used for signing and timings (default time.Now).
	Now       func() time.Time
	MaxBody   int64
	Logger    *slog.Logger
	UserAgent string
	// TracerProvider makes an inbound.offer client span per attempt (ADR 0034); nil means
	// no tracing.
	TracerProvider trace.TracerProvider
}

// HTTPOfferClient is the OfferClient over HTTP.
type HTTPOfferClient struct {
	client  *http.Client
	now     func() time.Time
	maxBody int64
	log     *slog.Logger
	ua      string
	tracer  trace.Tracer // nil: no spans
}

// NewOfferClient returns an HTTPOfferClient.
func NewOfferClient(opts OfferClientOptions) *HTTPOfferClient {
	client := &http.Client{}
	if opts.HTTPClient != nil {
		c := *opts.HTTPClient
		client = &c
	}
	client.CheckRedirect = noRedirect
	c := &HTTPOfferClient{client: client, now: opts.Now, maxBody: opts.MaxBody, log: opts.Logger, ua: opts.UserAgent,
		tracer: tracerOf(opts.TracerProvider)}
	if c.now == nil {
		c.now = time.Now
	}
	if c.maxBody <= 0 {
		c.maxBody = DefaultOfferMaxBody
	}
	if c.log == nil {
		c.log = slog.New(slog.DiscardHandler)
	}
	if c.ua == "" {
		c.ua = "gossip-callbacks/1"
	}
	return c
}

// Offer signs and posts ev to url and waits for the answer until ctx's deadline
// (DefaultOfferBudget when ctx has none). It fills ev's envelope in place: event_id when
// empty, sequence 1 when zero, occurred_at when zero, and offer_deadline_at from the
// deadline when zero. A connection failure (no response at all) is retried once, with
// the same event_id and X-Gossip-Delivery-Attempt 2, if the deadline has not passed.
// Any failure (transport, timeout, non-2xx, invalid or unknown-field answer, late
// answer) returns an *OfferError; the stats are filled as far as they got. Each attempt
// is an inbound.offer CLIENT span, a child of ctx's span (the call's), and its request
// context carries that span so the egress transport injects traceparent.
func (c *HTTPOfferClient) Offer(ctx context.Context, consumer Consumer, url string, ev *InboundOffer) (OfferAnswer, OfferStats, error) {
	var stats OfferStats
	deadline, ok := ctx.Deadline()
	if !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, DefaultOfferBudget)
		defer cancel()
		deadline, _ = ctx.Deadline()
	}
	h := ev.Header()
	if h.EventID == "" {
		h.EventID = NewEventID()
	}
	if h.Sequence == 0 {
		h.Sequence = 1
	}
	if h.OccurredAt.IsZero() {
		h.OccurredAt = At(c.now())
	}
	if ev.OfferDeadlineAt.IsZero() {
		ev.OfferDeadlineAt = At(deadline)
	}
	body, err := Encode(ev)
	if err != nil {
		return OfferAnswer{}, stats, &OfferError{Kind: OfferBadRequest, Err: err}
	}
	var ans OfferAnswer
	for attempt := 1; ; attempt++ {
		actx, span := c.startAttempt(ctx, url, attempt)
		var req *http.Request
		req, err = c.request(actx, url, h.EventID, body, attempt)
		if err != nil {
			telemetry.EndClientSpan(span, telemetry.OfferError, string(OfferBadRequest), 0, false)
			return OfferAnswer{}, stats, &OfferError{Kind: OfferBadRequest, Err: err}
		}
		now := c.now()
		if attempt == 1 {
			stats.SentAt = now
		}
		signing.SetHeaders(req.Header, consumer.secrets(), http.MethodPost, url, string(consumer.ID), now, body)
		ans, err = c.roundTrip(ctx, req, &stats)
		outcome, reason := OfferOutcome(err)
		telemetry.EndClientSpan(span, outcome, reason, stats.HTTPStatus, err == nil)
		// A connection failure (no response at all) is retried once while the budget
		// lasts; anything else, or a second failure, is final.
		if attempt > 1 || !isConnectionFailure(err, &stats) || ctx.Err() != nil {
			break
		}
		c.log.Info("inbound offer: connection failed; retrying once", "consumer", consumer.ID,
			"call_id", h.CallID, "event_id", h.EventID, "error", redactURL(err).Error())
	}
	stats.Elapsed = c.now().Sub(stats.SentAt)
	stats.Responded = stats.HTTPStatus != 0 && !noResponse(err)
	if err != nil {
		c.log.Info("inbound offer failed", "consumer", consumer.ID, "call_id", h.CallID,
			"event_id", h.EventID, "error", redactURL(err).Error(), "elapsed", stats.Elapsed)
		return OfferAnswer{}, stats, err
	}
	return ans, stats, nil
}

// startAttempt starts the inbound.offer span of one attempt.
func (c *HTTPOfferClient) startAttempt(ctx context.Context, url string, attempt int) (context.Context, trace.Span) {
	ctx, span := telemetry.StartClientSpan(c.tracer, ctx, trace.SpanContext{}, SpanInboundOffer)
	if span.IsRecording() {
		attrs := make([]attribute.KeyValue, 2, 3)
		attrs[0] = attribute.Int("attempt", attempt)
		attrs[1] = attribute.String("http.request.method", http.MethodPost)
		if kv, ok := telemetry.ServerAddressAttr(url); ok {
			attrs = append(attrs, kv)
		}
		span.SetAttributes(attrs...)
	}
	return ctx, span
}

// OfferOutcome maps an offer attempt's error to its outcome (telemetry.Offer*) and reason:
// answered (a valid answer, accept or reject), invalid (a 2xx without a valid answer),
// refused (a non-2xx), timeout, or error (a connection failure or a request that could not
// be built). The reason is the *OfferError's kind ("" for nil or another error).
func OfferOutcome(err error) (outcome, reason string) {
	if err == nil {
		return telemetry.OfferAnswered, ""
	}
	var oe *OfferError
	if !errors.As(err, &oe) {
		return telemetry.OfferError, ""
	}
	switch oe.Kind {
	case OfferInvalidAnswer:
		return telemetry.OfferInvalid, string(oe.Kind)
	case OfferHTTPStatus:
		return telemetry.OfferRefused, string(oe.Kind)
	case OfferTimeout:
		return telemetry.OfferTimeout, string(oe.Kind)
	}
	return telemetry.OfferError, string(oe.Kind)
}

// request builds one attempt of the offer; the caller signs it.
func (c *HTTPOfferClient) request(ctx context.Context, url, eventID string, body []byte, attempt int) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentTypeJSON)
	req.Header.Set("Accept", contentTypeJSON)
	req.Header.Set("User-Agent", c.ua)
	req.Header.Set(HeaderEvent, string(EventInboundOffer))
	req.Header.Set(HeaderEventID, eventID)
	req.Header.Set(HeaderDeliveryAttempt, strconv.Itoa(attempt))
	return req, nil
}

// noResponse reports whether err means no complete response: a timeout or a transport
// failure.
func noResponse(err error) bool {
	var oe *OfferError
	return errors.As(err, &oe) && (oe.Kind == OfferTimeout || oe.Kind == OfferTransport)
}

// isConnectionFailure reports whether err is a transport failure before any response.
func isConnectionFailure(err error, stats *OfferStats) bool {
	var oe *OfferError
	return errors.As(err, &oe) && oe.Kind == OfferTransport && stats.HTTPStatus == 0
}

func (c *HTTPOfferClient) roundTrip(ctx context.Context, req *http.Request, stats *OfferStats) (OfferAnswer, error) {
	resp, err := c.client.Do(req) //nolint:gosec // G704: offer URL is operator-configured or checked against the consumer's allowed prefixes (ADR 0022)
	if err != nil {
		return OfferAnswer{}, transportError(ctx, err)
	}
	defer func() { _ = resp.Body.Close() }()
	stats.HTTPStatus = resp.StatusCode
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return OfferAnswer{}, &OfferError{Kind: OfferHTTPStatus, HTTPStatus: resp.StatusCode}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, c.maxBody+1))
	if err != nil {
		return OfferAnswer{}, transportError(ctx, err)
	}
	if ctx.Err() != nil {
		return OfferAnswer{}, &OfferError{Kind: OfferTimeout, HTTPStatus: resp.StatusCode, Err: ctx.Err()}
	}
	if int64(len(raw)) > c.maxBody {
		return OfferAnswer{}, &OfferError{Kind: OfferInvalidAnswer, HTTPStatus: resp.StatusCode, Err: errors.New("answer body too large")}
	}
	ans, err := ParseOfferAnswer(raw)
	if err != nil {
		return OfferAnswer{}, &OfferError{Kind: OfferInvalidAnswer, HTTPStatus: resp.StatusCode, Err: err}
	}
	return ans, nil
}

func transportError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return &OfferError{Kind: OfferTimeout, Err: ctx.Err()}
	}
	return &OfferError{Kind: OfferTransport, Err: err}
}

// ParseOfferAnswer strictly validates and decodes an inbound offer answer: it must match
// inbound-offer-response.json, and unknown fields are rejected.
func ParseOfferAnswer(raw []byte) (OfferAnswer, error) {
	if err := contract.ValidateSchema(offerResponseSchema, raw); err != nil {
		return OfferAnswer{}, err
	}
	var ans OfferAnswer
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ans); err != nil {
		return OfferAnswer{}, fmt.Errorf("callbacks: decoding offer answer: %w", err)
	}
	if dec.More() {
		return OfferAnswer{}, errors.New("callbacks: trailing data after offer answer")
	}
	if ans.Action == ActionReject && ans.SIPStatus == 0 {
		ans.SIPStatus = DefaultRejectStatus
	}
	return ans, nil
}
