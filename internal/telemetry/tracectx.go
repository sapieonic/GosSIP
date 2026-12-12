package telemetry

import (
	"context"

	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// ScopeName is the instrumentation scope of every GosSIP tracer, meter and logger.
const ScopeName = "github.com/sapieonic/gossip"

// HeaderTraceID is the control API response header with the request's trace id.
const HeaderTraceID = "X-Gossip-Trace-Id"

// Tracer returns tp's GosSIP tracer, or a no-op tracer when tp is nil. Packages call it
// with their Options.TracerProvider.
func Tracer(tp trace.TracerProvider) trace.Tracer {
	if tp == nil {
		tp = noop.NewTracerProvider()
	}
	return tp.Tracer(ScopeName)
}

// FormatTraceParent renders a valid span context as a W3C traceparent ("" when invalid).
func FormatTraceParent(sc trace.SpanContext) string {
	if !sc.IsValid() {
		return ""
	}
	return "00-" + sc.TraceID().String() + "-" + sc.SpanID().String() + "-" + sc.TraceFlags().String()
}

// ParseTraceParent parses a W3C traceparent; ok is false for "" or anything invalid. The
// result is marked remote, so a parent-based sampler follows its sampled flag.
func ParseTraceParent(s string) (sc trace.SpanContext, ok bool) {
	if s == "" {
		return trace.SpanContext{}, false
	}
	carrier := propagation.MapCarrier{"traceparent": s}
	sc = trace.SpanContextFromContext(propagation.TraceContext{}.Extract(context.Background(), carrier))
	if !sc.IsValid() {
		return trace.SpanContext{}, false
	}
	return sc, true
}
