package telemetry

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel/trace"
)

func TestContextWithTraceParent(t *testing.T) {
	want := testSpanContext(t, true)
	ctx, ok := ContextWithTraceParent(context.Background(), FormatTraceParent(want))
	sc := trace.SpanContextFromContext(ctx)
	if !ok || !sc.IsRemote() || sc.TraceID() != want.TraceID() || sc.SpanID() != want.SpanID() || !sc.IsSampled() {
		t.Fatalf("ok %v span context %v, want %v remote", ok, sc, want)
	}
	for _, tp := range []string{"", "garbage", "00-00000000000000000000000000000000-00f067aa0ba902b7-01"} {
		base := context.Background()
		if ctx, ok := ContextWithTraceParent(base, tp); ok || ctx != base {
			t.Errorf("ContextWithTraceParent(%q) = %v, %v; want ctx unchanged, false", tp, ctx, ok)
		}
	}
}
