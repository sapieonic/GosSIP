package callbacks

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/signing"
)

const testConsumer core.ConsumerID = "agency"

const (
	testSecretOld = "gsk_test_agency_7f3c2a9e41b84d0c9a6e5f1d2b3c4a5e"
	testSecretNew = "gsk_test_agency_next_0b1c2d3e4f5061728394a5b6c7d8e9f0"
	testCallA     = "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7"
	testCallB     = "call_01KBZ3W9ZZ8Y7X6W5V4T3S2R1Q"
	testBoot      = "boot_01KBZ3HWBYHHHHHHHHHHHHHHHH"
)

var testEpoch = time.Date(2026, 12, 8, 10, 15, 30, 0, time.UTC)

// fakeClock advances only when Sleep is called; sleeps return at once.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	sleeps []time.Duration
}

func newFakeClock() *fakeClock { return &fakeClock{now: testEpoch} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.sleeps = append(c.sleeps, d)
	c.mu.Unlock()
	return nil
}

func (c *fakeClock) Sleeps() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.sleeps...)
}

// hit is one request seen by the receiver.
type hit struct {
	Path     string
	Event    string
	EventID  string
	CallID   string
	Sequence int64
	Attempt  int
	Nonce    string
	Status   int
	SigErr   error
	Body     []byte
	// TraceParent and TraceState are the request's trace headers ("" when none).
	TraceParent, TraceState string
}

// receiver is a consumer endpoint that verifies signatures and answers with respond.
type receiver struct {
	t        *testing.T
	srv      *httptest.Server
	verifier *signing.Verifier
	respond  func(h hit, n int) int // n counts requests for this event_id, from 1

	mu   sync.Mutex
	hits []hit
	per  map[string]int
}

func newReceiver(t *testing.T, clock *fakeClock, secrets []string, respond func(h hit, n int) int) *receiver {
	t.Helper()
	r := &receiver{t: t, respond: respond, per: map[string]int{}}
	r.verifier = signing.NewVerifier(string(testConsumer), secrets)
	r.verifier.Now = clock.Now
	r.srv = httptest.NewServer(http.HandlerFunc(r.serve))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *receiver) url(path string) string { return r.srv.URL + path }

func (r *receiver) serve(w http.ResponseWriter, req *http.Request) {
	body, sigErr := r.verifier.VerifyRequest(req, signing.RequestURL(req))
	if body == nil {
		body, _ = io.ReadAll(req.Body)
	}
	var env struct {
		Event    string `json:"event"`
		EventID  string `json:"event_id"`
		CallID   string `json:"call_id"`
		Sequence int64  `json:"sequence"`
	}
	_ = json.Unmarshal(body, &env)
	attempt, _ := strconv.Atoi(req.Header.Get(HeaderDeliveryAttempt))
	h := hit{
		Path: req.URL.Path, Event: env.Event, EventID: env.EventID, CallID: env.CallID,
		Sequence: env.Sequence, Attempt: attempt, Nonce: req.Header.Get(signing.HeaderNonce),
		SigErr: sigErr, Body: body, TraceParent: req.Header.Get("traceparent"),
		TraceState: req.Header.Get("tracestate"),
	}
	if req.Header.Get(HeaderEvent) != env.Event || req.Header.Get(HeaderEventID) != env.EventID {
		r.t.Errorf("X-Gossip-Event headers %q/%q do not match body %q/%q",
			req.Header.Get(HeaderEvent), req.Header.Get(HeaderEventID), env.Event, env.EventID)
	}
	r.mu.Lock()
	r.per[env.EventID]++
	n := r.per[env.EventID]
	r.mu.Unlock()
	status := http.StatusNoContent
	switch {
	case sigErr != nil:
		status = http.StatusUnauthorized
	case r.respond != nil:
		status = r.respond(h, n)
	}
	h.Status = status
	r.mu.Lock()
	r.hits = append(r.hits, h)
	r.mu.Unlock()
	w.WriteHeader(status)
}

func (r *receiver) Hits() []hit {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]hit(nil), r.hits...)
}

// recObserver records observer calls.
type recObserver struct {
	mu        sync.Mutex
	delivered []Delivery
	retried   []string
	dropped   []DropReason
}

func (o *recObserver) Delivered(d Delivery) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.delivered = append(o.delivered, d)
}

func (o *recObserver) Retried(_ Delivery, reason string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.retried = append(o.retried, reason)
}

func (o *recObserver) Dropped(_ Delivery, reason DropReason) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.dropped = append(o.dropped, reason)
}

func (o *recObserver) snapshot() ([]Delivery, []string, []DropReason) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]Delivery(nil), o.delivered...), append([]string(nil), o.retried...), append([]DropReason(nil), o.dropped...)
}

func testConsumers(callbackURL string, secrets ...string) ConsumerMap {
	if len(secrets) == 0 {
		secrets = []string{testSecretOld}
	}
	cs := make([]core.Secret, 0, len(secrets))
	for _, s := range secrets {
		cs = append(cs, core.Secret(s))
	}
	return ConsumerMap{testConsumer: {ID: testConsumer, CallbackSecrets: cs, CallbackURL: callbackURL}}
}

func newTestDispatcher(t *testing.T, opts Options) *Dispatcher {
	t.Helper()
	if opts.Rand == nil {
		opts.Rand = func() float64 { return 0 }
	}
	d, err := NewDispatcher(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = d.Close(ctx)
	})
	return d
}

func closeDispatcher(t *testing.T, d *Dispatcher) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := d.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func strPtr(s string) *string { return &s }
func intPtr(v int) *int       { return &v }

func ringing(callID string) *Ringing {
	return &Ringing{
		Envelope: Envelope{CallID: callID, Consumer: testConsumer, ClientRef: strPtr("lead-48213")},
		Leg:      testLeg(), SIPStatus: 180,
	}
}

func answer(callID string) *Answer {
	return &Answer{
		Envelope: Envelope{CallID: callID, Consumer: testConsumer},
		Leg:      testLeg(), Codec: "pcma", AnsweredAt: At(testEpoch.Add(9880 * time.Millisecond)), RingMS: 9880,
	}
}

func hangup(callID string) *Hangup {
	return &Hangup{
		Envelope: Envelope{CallID: callID, Consumer: testConsumer},
		Leg:      testLeg(),
		Outcome: Outcome{
			Status: core.StatusBusy, SIPStatus: 486, Q850: intPtr(17), EndedBy: core.EndedByRemote,
			RingMS: 6210, Timings: Timings{CreatedAt: At(testEpoch), RingingAt: At(testEpoch.Add(time.Second)), EndedAt: At(testEpoch.Add(6 * time.Second))},
		},
	}
}

func testLeg() Leg {
	return Leg{To: "+919812345678", From: "+918045671234", TrunkID: "vobiz-mumbai-1", SIPCallID: "6f1c2b3a@203.0.113.10"}
}
