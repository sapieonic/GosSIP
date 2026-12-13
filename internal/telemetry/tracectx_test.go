package telemetry

import (
	"testing"

	"go.opentelemetry.io/otel/trace"
)

func testSpanContext(t *testing.T, sampled bool) trace.SpanContext {
	t.Helper()
	tid, err := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	if err != nil {
		t.Fatal(err)
	}
	sid, err := trace.SpanIDFromHex("00f067aa0ba902b7")
	if err != nil {
		t.Fatal(err)
	}
	var flags trace.TraceFlags
	if sampled {
		flags = trace.FlagsSampled
	}
	return trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: flags})
}

func TestTraceParentRoundTrip(t *testing.T) {
	for _, sampled := range []bool{true, false} {
		sc := testSpanContext(t, sampled)
		s := FormatTraceParent(sc)
		want := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00"
		if sampled {
			want = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
		}
		if s != want {
			t.Fatalf("FormatTraceParent = %q, want %q", s, want)
		}
		got, ok := ParseTraceParent(s)
		if !ok {
			t.Fatalf("ParseTraceParent(%q) not ok", s)
		}
		if got.TraceID() != sc.TraceID() || got.SpanID() != sc.SpanID() || got.IsSampled() != sampled {
			t.Fatalf("round trip: got %v, want %v", got, sc)
		}
		if !got.IsRemote() {
			t.Fatal("parsed span context is not marked remote")
		}
	}
}

func TestFormatTraceParentInvalid(t *testing.T) {
	if s := FormatTraceParent(trace.SpanContext{}); s != "" {
		t.Fatalf("FormatTraceParent(invalid) = %q, want empty", s)
	}
}

func TestParseTraceParentInvalid(t *testing.T) {
	for _, s := range []string{
		"",
		"garbage",
		"00-00000000000000000000000000000000-00f067aa0ba902b7-01", // zero trace id
		"00-4bf92f3577b34da6a3ce929d0e0e4736-0000000000000000-01", // zero span id
		"ff-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", // forbidden version
		"00-4BF92F3577B34DA6A3CE929D0E0E4736-00F067AA0BA902B7-01", // upper case
		"00-4bf92f3577b34da6a3ce929d0e0e473-00f067aa0ba902b7-01",  // short trace id
		"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7",    // no flags
		"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01-extra",
	} {
		if sc, ok := ParseTraceParent(s); ok || sc.IsValid() {
			t.Errorf("ParseTraceParent(%q) = %v, %v; want invalid", s, sc, ok)
		}
	}
}

func TestTracerNilProvider(t *testing.T) {
	tr := Tracer(nil)
	if tr == nil {
		t.Fatal("Tracer(nil) = nil")
	}
	_, span := tr.Start(t.Context(), "x")
	defer span.End()
	if span.SpanContext().IsValid() || span.IsRecording() {
		t.Fatal("Tracer(nil) produced a real span")
	}
}
