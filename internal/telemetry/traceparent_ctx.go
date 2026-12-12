package telemetry

import (
	"context"

	"go.opentelemetry.io/otel/trace"
)

// ContextWithTraceParent returns ctx with the remote span context of tp, a stored W3C
// traceparent (FormatTraceParent), so spans started from it continue that trace. ok is
// false, and ctx is returned unchanged, when tp is empty or invalid.
func ContextWithTraceParent(ctx context.Context, tp string) (context.Context, bool) {
	sc, ok := ParseTraceParent(tp)
	if !ok {
		return ctx, false
	}
	return trace.ContextWithRemoteSpanContext(ctx, sc), true
}
