package telemetry

import (
	"context"
	"net/http"

	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// W3C Trace Context in and out (ADR 0032 §9): no baggage.

// Propagator returns W3C Trace Context when o is enabled, and an empty (no-op) composite
// propagator when o is nil.
func (o *OTel) Propagator() propagation.TextMapPropagator {
	if o == nil {
		return propagation.NewCompositeTextMapPropagator()
	}
	return propagation.TraceContext{}
}

// Extract returns ctx with the remote span context of h's traceparent and tracestate.
// ctx is returned unchanged when o is nil.
func (o *OTel) Extract(ctx context.Context, h http.Header) context.Context {
	if o == nil {
		return ctx
	}
	return o.Propagator().Extract(ctx, propagation.HeaderCarrier(h))
}

// Transport wraps rt so that every request carries traceparent and tracestate from its
// context. The request is cloned before headers are added, and a traceparent already set
// is never overwritten. rt is returned unchanged when o is nil; a nil rt means
// http.DefaultTransport.
func (o *OTel) Transport(rt http.RoundTripper) http.RoundTripper {
	if o == nil {
		return rt
	}
	if rt == nil {
		rt = http.DefaultTransport
	}
	return &injectingTransport{next: rt, prop: o.Propagator()}
}

type injectingTransport struct {
	next http.RoundTripper
	prop propagation.TextMapPropagator
}

func (t *injectingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("traceparent") != "" || !trace.SpanContextFromContext(req.Context()).IsValid() {
		return t.next.RoundTrip(req)
	}
	clone := req.Clone(req.Context())
	t.prop.Inject(req.Context(), propagation.HeaderCarrier(clone.Header))
	return t.next.RoundTrip(clone)
}
