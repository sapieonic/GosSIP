package control

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/telemetry/spancheck"
)

const (
	incomingTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	incomingParent  = "00f067aa0ba902b7"
	incomingTP      = "00-" + incomingTraceID + "-" + incomingParent + "-01"
)

func tracedHarness(t *testing.T, prop propagation.TextMapPropagator) (*harness, *tracetest.SpanRecorder) {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	h := newHarness(t, func(o *Options) { o.TracerProvider, o.Propagator = tp, prop })
	t.Cleanup(func() { spancheck.NoPersonalData(t, rec.Ended(), "request_id") }) // ADR 0036
	return h, rec
}

func spanAttrs(s sdktrace.ReadOnlySpan) map[attribute.Key]attribute.Value {
	m := map[attribute.Key]attribute.Value{}
	for _, kv := range s.Attributes() {
		m[kv.Key] = kv.Value
	}
	return m
}

func onlySpan(t *testing.T, rec *tracetest.SpanRecorder) sdktrace.ReadOnlySpan {
	t.Helper()
	ended := rec.Ended()
	if len(ended) != 1 {
		t.Fatalf("%d spans ended, want 1", len(ended))
	}
	spancheck.NoPersonalData(t, ended, "request_id") // ADR 0036
	rec.Reset()
	return ended[0]
}

func TestTracingCreateCallContinuesTraceparent(t *testing.T) {
	h, rec := tracedHarness(t, propagation.TraceContext{})
	var inHandler trace.SpanContext
	h.calls.dialHook = func(ctx context.Context, _ core.ConsumerID, _ api.CallCreateRequest) (api.Call, bool, error) {
		inHandler = trace.SpanContextFromContext(ctx)
		return api.Call{}, false, nil
	}
	r := h.do(tokAgency, http.MethodPost, callsPath, callBodyFor(t), "traceparent", incomingTP, "X-Request-Id", "0f8fad5b-d9cb-469f-a165-70867728950e")
	s := onlySpan(t, rec)
	if s.Name() != "POST /v1/calls" || s.SpanKind() != trace.SpanKindServer {
		t.Errorf("span %q kind %v, want POST /v1/calls server", s.Name(), s.SpanKind())
	}
	if got := s.SpanContext().TraceID().String(); got != incomingTraceID {
		t.Errorf("trace id %s, want the incoming %s", got, incomingTraceID)
	}
	if got := s.Parent().SpanID().String(); got != incomingParent || !s.Parent().IsRemote() {
		t.Errorf("parent %s (remote %v), want the incoming span %s", got, s.Parent().IsRemote(), incomingParent)
	}
	if got := r.header.Get(telemetry.HeaderTraceID); got != incomingTraceID {
		t.Errorf("%s = %q, want %s", telemetry.HeaderTraceID, got, incomingTraceID)
	}
	if inHandler.SpanID() != s.SpanContext().SpanID() {
		t.Errorf("the handler's context carries span %s, want the server span %s", inHandler.SpanID(), s.SpanContext().SpanID())
	}
	a := spanAttrs(s)
	for k, want := range map[attribute.Key]string{
		"http.request.method": "POST", "http.route": "/v1/calls", "request_id": "0f8fad5b-d9cb-469f-a165-70867728950e", "consumer": string(agency),
	} {
		if a[k].AsString() != want {
			t.Errorf("%s = %q, want %q", k, a[k].AsString(), want)
		}
	}
	if got := a["http.response.status_code"].AsInt64(); got != int64(r.status) {
		t.Errorf("status attribute %d, want %d", got, r.status)
	}
	if _, ok := a["error.type"]; ok {
		t.Errorf("error.type on a %d", r.status)
	}
}

// TestTracingTraceStateBounded: a tracestate of up to 512 bytes reaches the request's
// context; a longer one is dropped before extraction while the traceparent still applies.
func TestTracingTraceStateBounded(t *testing.T) {
	h, rec := tracedHarness(t, propagation.TraceContext{})
	var inHandler trace.SpanContext
	h.calls.dialHook = func(ctx context.Context, _ core.ConsumerID, _ api.CallCreateRequest) (api.Call, bool, error) {
		inHandler = trace.SpanContextFromContext(ctx)
		return api.Call{}, false, nil
	}
	// A valid tracestate of exactly maxTraceState bytes: k0=vvv…,k1=vvv…
	member := func(i, n int) string { return fmt.Sprintf("k%d=%s", i, strings.Repeat("v", n-3)) }
	fits := member(0, 255) + "," + member(1, 256)
	if len(fits) != maxTraceState {
		t.Fatalf("test tracestate is %d bytes", len(fits))
	}
	for _, tc := range []struct {
		name, ts string
		kept     bool
	}{
		{"short", "vendor=x", true},
		{"at the limit", fits, true},
		{"over the limit", fits + "x", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.do(tokAgency, http.MethodPost, callsPath, callBodyFor(t), "traceparent", incomingTP, "tracestate", tc.ts)
			s := onlySpan(t, rec)
			if s.SpanContext().TraceID().String() != incomingTraceID || s.Parent().SpanID().String() != incomingParent {
				t.Fatalf("span %v parent %v: the traceparent must apply", s.SpanContext(), s.Parent())
			}
			got := inHandler.TraceState().String()
			if tc.kept && got != tc.ts {
				t.Errorf("tracestate %q, want %q", got, tc.ts)
			}
			if !tc.kept && (got != "" || s.Parent().TraceState().Len() != 0) {
				t.Errorf("tracestate of %d bytes kept: %d bytes", len(tc.ts), len(got))
			}
		})
	}
}

// TestTracingUnsampledParent: a traceparent with flags 00 is followed: no span is
// recorded, the handler (and so the call) gets an unsampled span context in the incoming
// trace, with its tracestate, and the response still names the incoming trace id.
func TestTracingUnsampledParent(t *testing.T) {
	h, rec := tracedHarness(t, propagation.TraceContext{})
	var inHandler trace.SpanContext
	h.calls.dialHook = func(ctx context.Context, _ core.ConsumerID, _ api.CallCreateRequest) (api.Call, bool, error) {
		inHandler = trace.SpanContextFromContext(ctx)
		return api.Call{}, false, nil
	}
	tp := "00-" + incomingTraceID + "-" + incomingParent + "-00"
	r := h.do(tokAgency, http.MethodPost, callsPath, callBodyFor(t), "traceparent", tp, "tracestate", "vendor=x")
	if n := len(rec.Ended()) + len(rec.Started()); n != 0 {
		t.Errorf("%d spans recorded under an unsampled parent", n)
	}
	if got := r.header.Get(telemetry.HeaderTraceID); got != incomingTraceID {
		t.Errorf("%s = %q, want the incoming %s", telemetry.HeaderTraceID, got, incomingTraceID)
	}
	if inHandler.TraceID().String() != incomingTraceID || inHandler.IsSampled() || inHandler.TraceState().String() != "vendor=x" {
		t.Errorf("handler span context %v (sampled %v, tracestate %q)", inHandler, inHandler.IsSampled(), inHandler.TraceState())
	}
}

// TestTracingRequestIDOnSpan: the span's request_id is the server's id, or a client id
// shaped like one (hex, UUID, ULID, at most 64 characters); any other client value, which
// the response and logs still echo, is replaced on the span by a fresh server id.
func TestTracingRequestIDOnSpan(t *testing.T) {
	h, rec := tracedHarness(t, propagation.TraceContext{})
	hex32 := regexp.MustCompile(`^[0-9a-f]{32}$`)
	for _, tc := range []struct {
		name, sent string
		kept       bool
	}{
		{"uuid", "0f8fad5b-d9cb-469f-a165-70867728950e", true},
		{"hex", "4bf92f3577b34da6", true},
		{"ulid", "01ARZ3NDEKTSV4RRFFQ69G5FAV", true},
		{"hex of 64", strings.Repeat("a", 64), true},
		{"hex of 65", strings.Repeat("a", 65), false},
		{"free text", "req-trace-1", false},
		{"address", "198.51.100.7", false},
		{"number", "+919812345678", false},
		{"none", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hdr []string
			if tc.sent != "" {
				hdr = []string{"X-Request-Id", tc.sent}
			}
			r := h.do(tokAgency, http.MethodGet, "/v1/trunks", nil, hdr...)
			got := spanAttrs(onlySpan(t, rec))["request_id"].AsString()
			echoed := r.header.Get(RequestIDHeader)
			switch {
			case tc.kept:
				if got != tc.sent || echoed != tc.sent {
					t.Errorf("span %q, response %q, want %q on both", got, echoed, tc.sent)
				}
			case tc.sent == "":
				if got != echoed || !hex32.MatchString(got) {
					t.Errorf("span %q, response %q: want the server's id on both", got, echoed)
				}
			default:
				if got == tc.sent || !hex32.MatchString(got) {
					t.Errorf("span request_id %q for client id %q, want a server id", got, tc.sent)
				}
				if echoed != tc.sent {
					t.Errorf("response %q, want the client's %q echoed", echoed, tc.sent)
				}
			}
		})
	}
}

func TestTracingNewTraceAndErrorType(t *testing.T) {
	h, rec := tracedHarness(t, propagation.TraceContext{})
	h.calls.dialHook = func(context.Context, core.ConsumerID, api.CallCreateRequest) (api.Call, bool, error) {
		return api.Call{}, true, &codedErr{code: core.ErrDraining, retry: 5}
	}
	r := h.do(tokAgency, http.MethodPost, callsPath, callBodyFor(t))
	expectError(t, r, http.StatusServiceUnavailable, core.ErrDraining)
	s := onlySpan(t, rec)
	if s.Parent().IsValid() {
		t.Errorf("parent %v, want a root span", s.Parent())
	}
	if got := r.header.Get(telemetry.HeaderTraceID); got != s.SpanContext().TraceID().String() || len(got) != 32 {
		t.Errorf("%s = %q, want the span's trace id %s", telemetry.HeaderTraceID, got, s.SpanContext().TraceID())
	}
	if got := spanAttrs(s)["error.type"].AsString(); got != string(core.ErrDraining) {
		t.Errorf("error.type %q, want draining", got)
	}
	if s.Status().Code != codes.Error {
		t.Errorf("span status %v, want Error on a 503", s.Status())
	}

	// A 4xx is not a server error: error.type, but no Error status.
	r = h.do(tokAgency, http.MethodGet, "/v1/trunks/missing", nil)
	s = onlySpan(t, rec)
	if s.Name() != "GET /v1/trunks/{trunk_id}" || spanAttrs(s)["error.type"].AsString() != string(core.ErrNotFound) ||
		s.Status().Code == codes.Error {
		t.Errorf("span %q attrs %v status %v for %d", s.Name(), s.Attributes(), s.Status(), r.status)
	}
}

func TestTracingUnmatchedAndNoPathInAttributes(t *testing.T) {
	h, rec := tracedHarness(t, propagation.TraceContext{})
	h.do(tokAgency, http.MethodGet, "/v1/nothing/+918047112233?x=secret", nil, noValidation, "1")
	s := onlySpan(t, rec)
	if s.Name() != spanUnmatched {
		t.Errorf("span %q, want %q", s.Name(), spanUnmatched)
	}
	if _, ok := spanAttrs(s)["http.route"]; ok {
		t.Error("http.route on an unmatched request")
	}

	h.do(tokVoice, http.MethodPut, "/v1/dids/"+didNumber, fixture(t, "did-put-request.json"), "X-Request-Id", "put-did")
	s = onlySpan(t, rec)
	if s.Name() != "PUT /v1/dids/{number}" {
		t.Errorf("span %q, want PUT /v1/dids/{number}", s.Name())
	}
	for _, kv := range s.Attributes() {
		v := kv.Value.String()
		if strings.Contains(v, "918047112233") || strings.Contains(v, "/v1/dids/+") || strings.Contains(v, "127.0.0.1") ||
			strings.Contains(v, tokVoice) {
			t.Errorf("attribute %s = %q carries a number, path, address or token", kv.Key, v)
		}
		if strings.HasPrefix(string(kv.Key), "url.") || strings.HasPrefix(string(kv.Key), "client.") ||
			strings.HasPrefix(string(kv.Key), "http.request.header") {
			t.Errorf("attribute %s must not be recorded", kv.Key)
		}
	}
}

func TestTracingMethodIsBounded(t *testing.T) {
	h, rec := tracedHarness(t, nil)
	h.do("", "BREW", "/v1/trunks", nil, noValidation, "1")
	if got := spanAttrs(onlySpan(t, rec))["http.request.method"].AsString(); got != "_OTHER" {
		t.Errorf("http.request.method %q, want _OTHER", got)
	}
}

func TestTracingHealthNotTraced(t *testing.T) {
	h, rec := tracedHarness(t, propagation.TraceContext{})
	r := h.do("", http.MethodGet, healthPath, nil, "traceparent", incomingTP)
	expectStatus(t, r, http.StatusOK)
	if n := len(rec.Ended()) + len(rec.Started()); n != 0 {
		t.Errorf("%d spans for /v1/health, want none", n)
	}
	if got := r.header.Get(telemetry.HeaderTraceID); got != incomingTraceID {
		t.Errorf("%s = %q on health, want the incoming %s", telemetry.HeaderTraceID, got, incomingTraceID)
	}
	r = h.do("", http.MethodGet, healthPath, nil)
	if got := r.header.Get(telemetry.HeaderTraceID); got != "" {
		t.Errorf("%s = %q on health without traceparent, want none", telemetry.HeaderTraceID, got)
	}
}

func TestTracingNilPropagatorStartsNewTrace(t *testing.T) {
	h, rec := tracedHarness(t, nil)
	r := h.do(tokAgency, http.MethodGet, "/v1/trunks", nil, "traceparent", incomingTP)
	s := onlySpan(t, rec)
	if s.SpanContext().TraceID().String() == incomingTraceID || s.Parent().IsValid() {
		t.Error("the traceparent was extracted without a propagator")
	}
	if r.header.Get(telemetry.HeaderTraceID) != s.SpanContext().TraceID().String() {
		t.Errorf("%s = %q", telemetry.HeaderTraceID, r.header.Get(telemetry.HeaderTraceID))
	}
}

func TestTracingOffWithoutProvider(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.Propagator = propagation.TraceContext{} })
	var inHandler trace.SpanContext
	h.calls.dialHook = func(ctx context.Context, _ core.ConsumerID, _ api.CallCreateRequest) (api.Call, bool, error) {
		inHandler = trace.SpanContextFromContext(ctx)
		return api.Call{}, false, nil
	}
	r := h.do(tokAgency, http.MethodPost, callsPath, callBodyFor(t), "traceparent", incomingTP)
	if got := r.header.Get(telemetry.HeaderTraceID); got != "" {
		t.Errorf("%s = %q without a tracer provider", telemetry.HeaderTraceID, got)
	}
	if inHandler.IsValid() {
		t.Errorf("handler context carries %v without a tracer provider", inHandler)
	}
	r = h.do("", http.MethodGet, healthPath, nil, "traceparent", incomingTP)
	if got := r.header.Get(telemetry.HeaderTraceID); got != "" {
		t.Errorf("%s = %q on health without a tracer provider", telemetry.HeaderTraceID, got)
	}
}

// TestTracingUnauthenticatedParentIsOnlyALink: a request that does not authenticate cannot
// choose its trace (ADR 0041, amending ADR 0035 item 6). Its span is a new root, sampled
// by the operator's ratio alone, and the incoming traceparent is kept only as a span link;
// X-Gossip-Trace-Id names the edge's new trace. An authenticated consumer still continues
// its own trace (TestTracingCreateCallContinuesTraceparent).
func TestTracingUnauthenticatedParentIsOnlyALink(t *testing.T) {
	const badToken = "not-a-valid-token-but-long-enough-0123456789"

	// With roots sampled at (almost) zero, a forced sampled flag records nothing.
	rec := tracetest.NewSpanRecorder()
	lowTP := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(0.000001))))
	t.Cleanup(func() { _ = lowTP.Shutdown(context.Background()) })
	h := newHarness(t, func(o *Options) { o.TracerProvider, o.Propagator = lowTP, propagation.TraceContext{} })
	for _, tok := range []string{"", badToken} {
		r := h.do(tok, http.MethodPost, drainPath, nil, "traceparent", incomingTP, "tracestate", "vendor=x")
		expectError(t, r, http.StatusUnauthorized, core.ErrUnauthorized)
		if got := r.header.Get(telemetry.HeaderTraceID); got == incomingTraceID {
			t.Errorf("token %q: %s is the client's trace id", tok, telemetry.HeaderTraceID)
		}
	}
	if n := len(rec.Ended()); n != 0 {
		t.Fatalf("%d spans recorded for unauthenticated requests under a ~0 ratio, want 0", n)
	}

	// Recorded (always on), the span is a root with a link to the client's span context.
	h, rec = tracedHarness(t, propagation.TraceContext{})
	for _, tok := range []string{"", badToken} {
		h.do(tok, http.MethodGet, "/v1/trunks", nil, "traceparent", incomingTP, "tracestate", "vendor=x")
		s := onlySpan(t, rec)
		if s.Parent().IsValid() || s.SpanContext().TraceID().String() == incomingTraceID {
			t.Errorf("token %q: span trace %s parent %v: the unauthenticated traceparent was the parent",
				tok, s.SpanContext().TraceID(), s.Parent())
		}
		if s.SpanContext().TraceState().Len() != 0 {
			t.Errorf("token %q: tracestate %q kept", tok, s.SpanContext().TraceState())
		}
		links := s.Links()
		if len(links) != 1 || links[0].SpanContext.TraceID().String() != incomingTraceID ||
			links[0].SpanContext.SpanID().String() != incomingParent {
			t.Errorf("token %q: links %+v, want one link to the client's span context", tok, links)
		}
	}

	// The admin token is authenticated: its traceparent is the parent.
	h.do(tokAdmin, http.MethodPost, drainPath, []byte(`{}`), "traceparent", incomingTP)
	if s := onlySpan(t, rec); s.SpanContext().TraceID().String() != incomingTraceID || len(s.Links()) != 0 {
		t.Errorf("admin request: trace %s links %v, want the incoming trace and no link", s.SpanContext().TraceID(), s.Links())
	}
}
