package telemetry

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestServerAddressAttr(t *testing.T) {
	for raw, want := range map[string]string{
		"https://user:pw@Hooks.Example.com:8443/cb?token=x": "hooks.example.com",
		"wss://Media.Example.com:443/x?token=1":             "media.example.com",
		"https://10.0.0.1/cb":                               "",
		"http://[::1]:8080/cb":                              "",
		"::not a url":                                       "",
		"":                                                  "",
	} {
		kv, ok := ServerAddressAttr(raw)
		if ok != (want != "") || (ok && (kv.Key != "server.address" || kv.Value.AsString() != want)) {
			t.Errorf("ServerAddressAttr(%q) = %v, %v; want %q", raw, kv, ok, want)
		}
	}
}

func TestClientSpan(t *testing.T) {
	ctx, span := StartClientSpan(nil, context.Background(), trace.SpanContext{}, "x")
	if span.IsRecording() || ctx != context.Background() {
		t.Fatal("nil tracer made a span")
	}
	EndClientSpan(span, "error", "", 0, false)

	rec := tracetest.NewSpanRecorder()
	tr := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)).Tracer("test")
	parent, _ := ParseTraceParent("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	_, span = StartClientSpan(tr, context.Background(), parent, "x")
	EndClientSpan(span, "refused", "http_status", 500, false)
	s := rec.Ended()[0]
	if s.SpanKind() != trace.SpanKindClient || s.Parent().SpanID() != parent.SpanID() {
		t.Errorf("kind %v parent %v", s.SpanKind(), s.Parent())
	}
	if s.Status().Code != codes.Error || s.Status().Description != "refused" || len(s.Attributes()) != 3 {
		t.Errorf("status %v attributes %v", s.Status(), s.Attributes())
	}
}
