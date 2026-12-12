package callbacks

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/telemetry/spancheck"
)

// tracing returns a tracer provider that records every span, and the parent span context
// of a finished "call" span.
func tracing(t *testing.T) (*sdktrace.TracerProvider, *tracetest.SpanRecorder, trace.SpanContext) {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	t.Cleanup(func() { spancheck.NoPersonalData(t, rec.Ended(), "call_id", "event_id") }) // ADR 0036
	_, call := tp.Tracer("test").Start(context.Background(), "call")
	call.End()
	return tp, rec, call.SpanContext()
}

// injecting is the egress client of production (telemetry.OTel.Transport): it injects
// traceparent from the request context.
func injecting(rt http.RoundTripper) *http.Client {
	return &http.Client{Transport: (&telemetry.OTel{}).Transport(rt)}
}

func spansNamed(rec *tracetest.SpanRecorder, name string) []sdktrace.ReadOnlySpan {
	var out []sdktrace.ReadOnlySpan
	for _, s := range rec.Ended() {
		if s.Name() == name {
			out = append(out, s)
		}
	}
	return out
}

func attrsOf(s sdktrace.ReadOnlySpan) map[attribute.Key]attribute.Value {
	m := map[attribute.Key]attribute.Value{}
	for _, kv := range s.Attributes() {
		m[kv.Key] = kv.Value
	}
	return m
}

// noURLInAttrs fails when an attribute carries an address, a path or a query.
func noURLInAttrs(t *testing.T, s sdktrace.ReadOnlySpan, bad ...string) {
	t.Helper()
	for _, kv := range s.Attributes() {
		v := kv.Value.String()
		for _, b := range append([]string{"127.0.0.1", "://", "?"}, bad...) {
			if strings.Contains(v, b) {
				t.Errorf("%s: attribute %s = %q contains %q", s.Name(), kv.Key, v, b)
			}
		}
	}
}

// attemptObserver records AttemptObserver calls.
type attemptObserver struct {
	recObserver
	mu       sync.Mutex
	attempts []int
	oks      []bool
}

func (o *attemptObserver) Attempted(d Delivery, ok bool, elapsed time.Duration) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if elapsed < 0 {
		panic("negative attempt duration")
	}
	o.attempts = append(o.attempts, d.Attempt)
	o.oks = append(o.oks, ok)
}

func TestCallbackSpanPerAttempt(t *testing.T) {
	tp, rec, callSC := tracing(t)
	clock := newFakeClock()
	rcv := newReceiver(t, clock, []string{testSecretOld}, func(h hit, n int) int {
		switch {
		case h.Event == string(EventRinging) && n == 1:
			return http.StatusServiceUnavailable
		case h.Event == string(EventAnswer):
			return http.StatusBadRequest
		}
		return http.StatusNoContent
	})
	obs := &attemptObserver{}
	d := newTestDispatcher(t, Options{Consumers: testConsumers(rcv.url("/events?token=s3cret")), Clock: clock,
		Observer: obs, TracerProvider: tp, HTTPClient: injecting(nil)})
	d.BeginCall(testCallA, CallConfig{Trace: callSC})
	d.BeginCall(testCallA, CallConfig{}) // a later update without a trace keeps it
	d.Emit(ringing(testCallA))
	d.Emit(answer(testCallA))
	closeDispatcher(t, d)

	spans := spansNamed(rec, SpanCallbackDeliver)
	hits := rcv.Hits()
	if len(spans) != 3 || len(hits) != 3 {
		t.Fatalf("%d spans, %d requests; want 3 and 3", len(spans), len(hits))
	}
	want := []struct {
		event, outcome, reason string
		attempt, status        int
	}{
		{string(EventRinging), OutcomeRetry, RetryHTTP5xx, 1, 503},
		{string(EventRinging), OutcomeDelivered, "", 2, 204},
		{string(EventAnswer), OutcomeDropped, string(DropHTTP4xx), 1, 400},
	}
	for i, s := range spans {
		a := attrsOf(s)
		w := want[i]
		if a["event"].AsString() != w.event || a["outcome"].AsString() != w.outcome || a["reason"].AsString() != w.reason ||
			a["attempt"].AsInt64() != int64(w.attempt) || a["http.response.status_code"].AsInt64() != int64(w.status) ||
			a["call_id"].AsString() != testCallA || a["consumer"].AsString() != string(testConsumer) {
			t.Errorf("span %d: %v, want %+v", i, s.Attributes(), w)
		}
		if s.SpanKind() != trace.SpanKindClient {
			t.Errorf("span %d kind %v", i, s.SpanKind())
		}
		if s.Parent().SpanID() != callSC.SpanID() || s.SpanContext().TraceID() != callSC.TraceID() {
			t.Errorf("span %d parent %v, want the call span %v", i, s.Parent(), callSC)
		}
		if (s.Status().Code == codes.Error) != (w.outcome != OutcomeDelivered) {
			t.Errorf("span %d status %v for outcome %s", i, s.Status(), w.outcome)
		}
		if _, ok := a["server.address"]; ok {
			t.Errorf("span %d: server.address for an IP literal host", i)
		}
		noURLInAttrs(t, s, "s3cret", "/events")
		if got, want := hits[i].TraceParent, telemetry.FormatTraceParent(s.SpanContext()); got != want {
			t.Errorf("request %d traceparent %q, want the attempt span's %q", i, got, want)
		}
	}
	obs.mu.Lock()
	defer obs.mu.Unlock()
	if !reflect.DeepEqual(obs.attempts, []int{1, 2, 1}) || !reflect.DeepEqual(obs.oks, []bool{false, true, false}) {
		t.Errorf("AttemptObserver got attempts %v oks %v", obs.attempts, obs.oks)
	}
}

// TestCallbackTraceState: the consumer's tracestate, carried in the call's span context,
// goes out on the callback request with the attempt span's traceparent; with an unsampled
// call no span is recorded and the request carries the call's trace id, unsampled.
func TestCallbackTraceState(t *testing.T) {
	for _, sampled := range []bool{true, false} {
		t.Run(map[bool]string{true: "sampled", false: "unsampled"}[sampled], func(t *testing.T) {
			tp, rec, callSC := tracing(t)
			ts, err := trace.ParseTraceState("vendor=x")
			if err != nil {
				t.Fatal(err)
			}
			flags := callSC.TraceFlags().WithSampled(sampled)
			callSC = callSC.WithTraceState(ts).WithTraceFlags(flags)
			clock := newFakeClock()
			rcv := newReceiver(t, clock, []string{testSecretOld}, func(hit, int) int { return http.StatusNoContent })
			d := newTestDispatcher(t, Options{Consumers: testConsumers(rcv.url("/events")), Clock: clock,
				TracerProvider: tp, HTTPClient: injecting(nil)})
			d.BeginCall(testCallA, CallConfig{Trace: callSC})
			d.Emit(ringing(testCallA))
			closeDispatcher(t, d)

			hits := rcv.Hits()
			if len(hits) != 1 {
				t.Fatalf("%d requests", len(hits))
			}
			if hits[0].TraceState != "vendor=x" {
				t.Errorf("tracestate %q, want vendor=x", hits[0].TraceState)
			}
			spans := spansNamed(rec, SpanCallbackDeliver)
			if !sampled {
				want := "00-" + callSC.TraceID().String() + "-"
				if len(spans) != 0 || !strings.HasPrefix(hits[0].TraceParent, want) || !strings.HasSuffix(hits[0].TraceParent, "-00") {
					t.Errorf("%d spans, traceparent %q; want none and %s…-00", len(spans), hits[0].TraceParent, want)
				}
				return
			}
			if len(spans) != 1 || hits[0].TraceParent != telemetry.FormatTraceParent(spans[0].SpanContext()) {
				t.Errorf("%d spans, traceparent %q", len(spans), hits[0].TraceParent)
			}
		})
	}
}

func TestCallbackSpanExpired(t *testing.T) {
	tp, rec, _ := tracing(t)
	clock := newFakeClock()
	rcv := newReceiver(t, clock, []string{testSecretOld}, func(hit, int) int { return http.StatusBadGateway })
	d := newTestDispatcher(t, Options{Consumers: testConsumers(rcv.url("/events")), Clock: clock, TracerProvider: tp,
		Retry: RetryPolicy{Initial: time.Second, Max: time.Second, MaxElapsed: 1500 * time.Millisecond}})
	d.Emit(hangup(testCallB)) // never begun: a root span
	closeDispatcher(t, d)
	spans := spansNamed(rec, SpanCallbackDeliver)
	if len(spans) == 0 {
		t.Fatal("no spans")
	}
	last := attrsOf(spans[len(spans)-1])
	if last["outcome"].AsString() != OutcomeDropped || last["reason"].AsString() != string(DropExpired) {
		t.Errorf("last attempt %v, want dropped retries_exhausted", spans[len(spans)-1].Attributes())
	}
	if spans[0].Parent().IsValid() {
		t.Errorf("parent %v for a call without a trace, want a root", spans[0].Parent())
	}
}

func TestCallbackTraceSurvivesOutbox(t *testing.T) {
	tp, rec, callSC := tracing(t)
	clock := newFakeClock()
	var up atomic.Bool
	rcv := newReceiver(t, clock, []string{testSecretOld}, func(hit, int) int {
		if up.Load() {
			return http.StatusNoContent
		}
		return http.StatusServiceUnavailable
	})
	store := NewMemoryStore()
	d1, err := NewDispatcher(Options{Consumers: testConsumers(rcv.url("/events")), Clock: blockingClock{clock}, Store: store,
		Rand: func() float64 { return 0 }, TracerProvider: tp, HTTPClient: injecting(nil)})
	if err != nil {
		t.Fatal(err)
	}
	d1.BeginCall(testCallA, CallConfig{Trace: callSC})
	d1.Emit(hangup(testCallA))
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := d1.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close: %v", err)
	}
	ps, _ := store.Load(context.Background())
	if len(ps) != 1 || ps[0].TraceParent != telemetry.FormatTraceParent(callSC) {
		t.Fatalf("outbox %+v, want one event with the call's traceparent", ps)
	}
	// The one attempt got a 503 and is a retry; the back-off wait was cut by the shutdown.
	if s := spansNamed(rec, SpanCallbackDeliver); len(s) != 1 || attrsOf(s[0])["outcome"].AsString() != OutcomeRetry {
		t.Fatalf("first process: spans %v", s)
	}
	rec.Reset()

	up.Store(true)
	d2 := newTestDispatcher(t, Options{Consumers: testConsumers(rcv.url("/events")), Clock: clock, Store: store,
		TracerProvider: tp, HTTPClient: injecting(nil)})
	if n, err := d2.Restore(context.Background()); n != 1 || err != nil {
		t.Fatalf("Restore = %d, %v", n, err)
	}
	closeDispatcher(t, d2)
	spans := spansNamed(rec, SpanCallbackDeliver)
	if len(spans) != 1 {
		t.Fatalf("%d spans after restore, want 1", len(spans))
	}
	s := spans[0]
	if s.SpanContext().TraceID() != callSC.TraceID() || s.Parent().SpanID() != callSC.SpanID() {
		t.Errorf("restored attempt %v parent %v, want a child of %v", s.SpanContext(), s.Parent(), callSC)
	}
	if attrsOf(s)["outcome"].AsString() != OutcomeDelivered {
		t.Errorf("restored attempt %v", s.Attributes())
	}
	hits := delivered(rcv.Hits())
	if len(hits) != 1 || hits[0].TraceParent != telemetry.FormatTraceParent(s.SpanContext()) {
		t.Errorf("delivered %+v, want traceparent %s", hits, telemetry.FormatTraceParent(s.SpanContext()))
	}
}

func TestRestoreIgnoresBadTraceParent(t *testing.T) {
	tp, rec, _ := tracing(t)
	clock := newFakeClock()
	rcv := newReceiver(t, clock, []string{testSecretOld}, nil)
	store := NewMemoryStore()
	ev := hangup(testCallA)
	ev.EventID, ev.Sequence, ev.OccurredAt = "evt_1", 1, At(testEpoch)
	body, err := Encode(ev)
	if err != nil {
		t.Fatal(err)
	}
	_ = store.Save(context.Background(), Pending{EventID: "evt_1", Consumer: testConsumer, CallID: testCallA,
		Event: EventHangup, Sequence: 1, URL: rcv.url("/events"), Body: body, QueuedAt: testEpoch, TraceParent: "00-garbage"})
	d := newTestDispatcher(t, Options{Consumers: testConsumers(rcv.url("/events")), Clock: clock, Store: store, TracerProvider: tp})
	if n, err := d.Restore(context.Background()); n != 1 || err != nil {
		t.Fatalf("Restore = %d, %v", n, err)
	}
	closeDispatcher(t, d)
	spans := spansNamed(rec, SpanCallbackDeliver)
	if len(spans) != 1 || spans[0].Parent().IsValid() {
		t.Fatalf("spans %v, want one root", spans)
	}
}

func TestCallbackNoTracerNoTraceparent(t *testing.T) {
	_, _, callSC := tracing(t)
	clock := newFakeClock()
	rcv := newReceiver(t, clock, []string{testSecretOld}, nil)
	d := newTestDispatcher(t, Options{Consumers: testConsumers(rcv.url("/events")), Clock: clock, HTTPClient: injecting(nil)})
	d.BeginCall(testCallA, CallConfig{Trace: callSC})
	d.Emit(ringing(testCallA))
	closeDispatcher(t, d)
	if h := rcv.Hits(); len(h) != 1 || h[0].TraceParent != "" {
		t.Fatalf("hits %+v, want one without traceparent", h)
	}
}

func TestServerAddress(t *testing.T) {
	for raw, want := range map[string]string{
		"https://user:pw@Hooks.Example.com:8443/cb?token=x": "hooks.example.com",
		"wss://media.example.org/ws":                        "media.example.org",
		"https://10.0.0.1/cb":                               "",
		"http://[::1]:8080/cb":                              "",
		"::not a url":                                       "",
	} {
		if got := serverAddress(raw); got != want {
			t.Errorf("serverAddress(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestOfferSpans(t *testing.T) {
	stream := fixture(t, "inbound-offer-response-stream.json")
	tests := []struct {
		name     string
		status   int
		body     []byte
		outcome  string
		reason   string
		errStat  bool
		wantCode int64
	}{
		{"answered", 200, stream, telemetry.OfferAnswered, "", false, 200},
		{"refused", 500, nil, telemetry.OfferRefused, string(OfferHTTPStatus), true, 500},
		{"invalid", 200, []byte(`{"action":"maybe"}`), telemetry.OfferInvalid, string(OfferInvalidAnswer), true, 200},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tp, rec, callSC := tracing(t)
			var got string
			srv := offerServer(t, func(w http.ResponseWriter, r *http.Request) {
				got = r.Header.Get("traceparent")
				respondWith(tt.status, tt.body)(w, r)
			})
			ctx := trace.ContextWithSpanContext(context.Background(), callSC)
			_, _, _ = NewOfferClient(OfferClientOptions{TracerProvider: tp, HTTPClient: injecting(nil)}).
				Offer(ctx, voiceCore, srv.URL+"/inbound/offer?sig=s3cret", testOffer())
			spans := spansNamed(rec, SpanInboundOffer)
			if len(spans) != 1 {
				t.Fatalf("%d spans", len(spans))
			}
			s := spans[0]
			a := attrsOf(s)
			if a["outcome"].AsString() != tt.outcome || a["reason"].AsString() != tt.reason || a["attempt"].AsInt64() != 1 ||
				a["http.response.status_code"].AsInt64() != tt.wantCode || s.SpanKind() != trace.SpanKindClient {
				t.Errorf("span %v kind %v", s.Attributes(), s.SpanKind())
			}
			if (s.Status().Code == codes.Error) != tt.errStat {
				t.Errorf("status %v", s.Status())
			}
			if s.Parent().SpanID() != callSC.SpanID() {
				t.Errorf("parent %v, want the call span", s.Parent())
			}
			if got != telemetry.FormatTraceParent(s.SpanContext()) {
				t.Errorf("traceparent %q, want the offer span's", got)
			}
			noURLInAttrs(t, s, "s3cret", "/inbound")
		})
	}
}

func TestOfferSpansConnectionFailureAndTimeout(t *testing.T) {
	tp, rec, _ := tracing(t)
	rt := &failFirst{}
	rt.n.Store(5)
	_, _, _ = NewOfferClient(OfferClientOptions{TracerProvider: tp, HTTPClient: injecting(rt)}).
		Offer(context.Background(), voiceCore, "https://offers.example.com/offer", testOffer())
	spans := spansNamed(rec, SpanInboundOffer)
	if len(spans) != 2 {
		t.Fatalf("%d spans, want 2 (one retry)", len(spans))
	}
	for i, s := range spans {
		a := attrsOf(s)
		if a["outcome"].AsString() != telemetry.OfferError || a["attempt"].AsInt64() != int64(i+1) ||
			a["server.address"].AsString() != "offers.example.com" {
			t.Errorf("span %d %v", i, s.Attributes())
		}
		if _, ok := a["http.response.status_code"]; ok {
			t.Errorf("span %d has a status without a response", i)
		}
	}

	rec.Reset()
	srv := offerServer(t, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, _, _ = NewOfferClient(OfferClientOptions{TracerProvider: tp}).Offer(ctx, voiceCore, srv.URL+"/offer", testOffer())
	spans = spansNamed(rec, SpanInboundOffer)
	if len(spans) != 1 || attrsOf(spans[0])["outcome"].AsString() != telemetry.OfferTimeout {
		t.Fatalf("timeout spans %v", spans)
	}
}
