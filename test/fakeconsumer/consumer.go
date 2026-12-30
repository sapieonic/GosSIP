package fakeconsumer

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/signing"
)

// DefaultConsumerID is the consumer id used when Options.ConsumerID is empty.
const DefaultConsumerID = "agency"

// DefaultSecret is the callback secret used when Options.Secrets is empty. Test-only.
const DefaultSecret = "gsk_test_fakeconsumer_0123456789abcdef0123456789abcdef"

// DefaultToken is the control API bearer token used when Options.Token is empty. Test-only.
const DefaultToken = "gtk_test_fakeconsumer_token_0123456789abcdef"

// Options configures a Consumer. The zero value is usable.
type Options struct {
	// ConsumerID is the consumer id the edge must sign with (X-Gossip-Consumer) and put in
	// every callback body. Default DefaultConsumerID.
	ConsumerID string
	// Secrets are the callback secrets the verifier accepts: one, or two while rotating.
	// Default []string{DefaultSecret}.
	Secrets []string
	// Token is the control API bearer token used by Control. Default DefaultToken.
	Token string
	// Now is the verifier's clock; nil means time.Now.
	Now func() time.Time
	// Logger receives debug logs; nil discards them.
	Logger *slog.Logger
	// NoAutoFail disables the cleanup check that fails the test when violations or signature
	// rejections were recorded and not taken with TakeViolations / TakeRejections.
	NoAutoFail bool
}

// Consumer is a fake consumer product (Agency or voice-core) for end-to-end tests. It serves
// the callback receiver, the inbound offer endpoint and the media WebSocket endpoint on one
// plain-HTTP httptest server, and checks everything it receives against the v1 contracts.
// All methods are safe for concurrent use.
type Consumer struct {
	tb       testing.TB
	id       string
	secrets  []string
	token    string
	log      *slog.Logger
	verifier *signing.Verifier
	srv      *httptest.Server

	mu         sync.Mutex
	changed    chan struct{} // closed and replaced on every state change
	closed     bool
	events     []Event
	deliveries []Delivery
	// edge-started events and their attempts, apart from the calls' ones
	edgeStarts     []Event
	edgeDeliveries []Delivery
	rejections     []Rejection
	violations     []Violation
	seqs           map[string]int    // call id → highest sequence seen (first delivery of each event)
	seen           map[string][]byte // event id → body of its first delivery
	attempts       map[string]int    // event id → verified, valid delivery attempts
	inflight       map[string]string // call id → event id being delivered
	failures       []*failurePlan    // callback failure injection, in order
	down           bool              // callback endpoint outage (SetCallbackOutage)
	downStatus     int
	offerPol       map[string]OfferPolicy
	streamBeh      map[string]StreamBehaviour
	streams        []*Stream
	byLabel        map[string][]*Stream // label → streams in connection order
	defaultPol     OfferPolicy
}

// New starts a fake consumer and registers its shutdown (and, unless opts.NoAutoFail, the
// violation check) with tb.Cleanup.
func New(tb testing.TB, opts Options) *Consumer {
	tb.Helper()
	if opts.ConsumerID == "" {
		opts.ConsumerID = DefaultConsumerID
	}
	if len(opts.Secrets) == 0 {
		opts.Secrets = []string{DefaultSecret}
	}
	if opts.Token == "" {
		opts.Token = DefaultToken
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	v := signing.NewVerifier(opts.ConsumerID, append([]string(nil), opts.Secrets...))
	if opts.Now != nil {
		v.Now = opts.Now
		v.Nonces = signing.NewMemoryNonceCache(opts.Now, 0)
	}
	c := &Consumer{
		tb:        tb,
		id:        opts.ConsumerID,
		secrets:   append([]string(nil), opts.Secrets...),
		token:     opts.Token,
		log:       opts.Logger.With("fakeconsumer", opts.ConsumerID),
		verifier:  v,
		changed:   make(chan struct{}),
		seqs:      map[string]int{},
		seen:      map[string][]byte{},
		attempts:  map[string]int{},
		inflight:  map[string]string{},
		offerPol:  map[string]OfferPolicy{},
		streamBeh: map[string]StreamBehaviour{},
		byLabel:   map[string][]*Stream{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+callbackPrefix+"{label}", c.handleCallback)
	mux.HandleFunc("POST "+offerPrefix+"{label}", c.handleOffer)
	mux.HandleFunc("GET "+streamPrefix+"{label}", c.handleStream)
	c.srv = httptest.NewServer(mux)
	tb.Cleanup(func() {
		c.Close()
		if opts.NoAutoFail {
			return
		}
		for _, v := range c.Violations() {
			tb.Errorf("fakeconsumer %s: contract violation: %s", c.id, v)
		}
		for _, r := range c.Rejections() {
			tb.Errorf("fakeconsumer %s: unexpected signature rejection: %s", c.id, r)
		}
	})
	return c
}

const (
	callbackPrefix = "/callbacks/"
	offerPrefix    = "/offers/"
	streamPrefix   = "/streams/"
	defaultLabel   = "default"
)

// ID returns the consumer id.
func (c *Consumer) ID() string { return c.id }

// Secrets returns the callback secrets the edge must be configured with.
func (c *Consumer) Secrets() []string { return append([]string(nil), c.secrets...) }

// Token returns the control API bearer token.
func (c *Consumer) Token() string { return c.token }

// BaseURL returns the http:// base URL of the fake consumer's server.
func (c *Consumer) BaseURL() string { return c.srv.URL }

// URLPrefix returns the prefix every URL of this consumer starts with, for the edge's
// allowed URL prefixes (both http:// and ws:// forms are returned).
func (c *Consumer) URLPrefix() []string {
	return []string{c.srv.URL + "/", wsURL(c.srv.URL) + "/"}
}

// CallbackURL returns the default callback URL (label "default").
func (c *Consumer) CallbackURL() string { return c.CallbackURLFor(defaultLabel) }

// CallbackURLFor returns a callback URL with its own label, to check per-event and per-call
// URL resolution: each recorded Event carries the label it arrived on.
func (c *Consumer) CallbackURLFor(label string) string { return c.srv.URL + callbackPrefix + label }

// OfferURL returns the default inbound offer URL (label "default").
func (c *Consumer) OfferURL() string { return c.OfferURLFor(defaultLabel) }

// OfferURLFor returns an inbound offer URL with its own label, answered by the policy set
// with SetOfferPolicyFor(label, ...) or else the default policy.
func (c *Consumer) OfferURLFor(label string) string { return c.srv.URL + offerPrefix + label }

// StreamURL returns a ws:// stream_url for label. Use one label per call (for example the
// test's name for the call) so streams can be told apart before the start frame arrives.
func (c *Consumer) StreamURL(label string) string {
	return wsURL(c.srv.URL) + streamPrefix + label
}

// Close stops the server and closes every open media socket abruptly. It is called by
// tb.Cleanup; calling it earlier simulates the consumer going away.
func (c *Consumer) Close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	streams := append([]*Stream(nil), c.streams...)
	c.mu.Unlock()
	for _, s := range streams {
		s.CloseAbruptly()
	}
	c.srv.CloseClientConnections()
	c.srv.Close()
	c.notify()
}

func wsURL(httpURL string) string { return "ws" + strings.TrimPrefix(httpURL, "http") }

// notify wakes every waiter. Call without c.mu held; use notifyLocked with it held.
func (c *Consumer) notify() {
	c.mu.Lock()
	c.notifyLocked()
	c.mu.Unlock()
}

func (c *Consumer) notifyLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

// waitFor calls check under c.mu until it reports done, ctx ends or the consumer is closed.
func (c *Consumer) waitFor(ctx context.Context, what string, check func() bool) error {
	for {
		c.mu.Lock()
		if check() {
			c.mu.Unlock()
			return nil
		}
		ch, closed := c.changed, c.closed
		c.mu.Unlock()
		if closed {
			return fmt.Errorf("fakeconsumer: closed while waiting for %s", what)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("fakeconsumer: waiting for %s: %w", what, ctx.Err())
		case <-ch:
		}
	}
}
