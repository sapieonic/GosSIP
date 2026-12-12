package control

import (
	"context"
	"net/http"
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
	r := h.do(tokAgency, http.MethodPost, callsPath, callBodyFor(t), "traceparent", incomingTP, "X-Request-Id", "req-trace-1")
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
	if got := r.header.Get(TraceIDHeader); got != incomingTraceID {
		t.Errorf("%s = %q, want %s", TraceIDHeader, got, incomingTraceID)
	}
	if inHandler.SpanID() != s.SpanContext().SpanID() {
		t.Errorf("the handler's context carries span %s, want the server span %s", inHandler.SpanID(), s.SpanContext().SpanID())
	}
	a := spanAttrs(s)
	for k, want := range map[attribute.Key]string{
		"http.request.method": "POST", "http.route": "/v1/calls", "request_id": "req-trace-1", "consumer": string(agency),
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
	if got := r.header.Get(TraceIDHeader); got != s.SpanContext().TraceID().String() || len(got) != 32 {
		t.Errorf("%s = %q, want the span's trace id %s", TraceIDHeader, got, s.SpanContext().TraceID())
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
	if got := r.header.Get(TraceIDHeader); got != incomingTraceID {
		t.Errorf("%s = %q on health, want the incoming %s", TraceIDHeader, got, incomingTraceID)
	}
	r = h.do("", http.MethodGet, healthPath, nil)
	if got := r.header.Get(TraceIDHeader); got != "" {
		t.Errorf("%s = %q on health without traceparent, want none", TraceIDHeader, got)
	}
}

func TestTracingNilPropagatorStartsNewTrace(t *testing.T) {
	h, rec := tracedHarness(t, nil)
	r := h.do(tokAgency, http.MethodGet, "/v1/trunks", nil, "traceparent", incomingTP)
	s := onlySpan(t, rec)
	if s.SpanContext().TraceID().String() == incomingTraceID || s.Parent().IsValid() {
		t.Error("the traceparent was extracted without a propagator")
	}
	if r.header.Get(TraceIDHeader) != s.SpanContext().TraceID().String() {
		t.Errorf("%s = %q", TraceIDHeader, r.header.Get(TraceIDHeader))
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
	if got := r.header.Get(TraceIDHeader); got != "" {
		t.Errorf("%s = %q without a tracer provider", TraceIDHeader, got)
	}
	if inHandler.IsValid() {
		t.Errorf("handler context carries %v without a tracer provider", inHandler)
	}
	r = h.do("", http.MethodGet, healthPath, nil, "traceparent", incomingTP)
	if got := r.header.Get(TraceIDHeader); got != "" {
		t.Errorf("%s = %q on health without a tracer provider", TraceIDHeader, got)
	}
}
