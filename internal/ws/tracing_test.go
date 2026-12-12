package ws

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/telemetry/spancheck"
)

func tracedOptions(t *testing.T) (Options, *tracetest.SpanRecorder, trace.SpanContext) {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	t.Cleanup(func() { spancheck.NoPersonalData(t, rec.Ended(), "call_id") }) // ADR 0036
	_, call := tp.Tracer("test").Start(context.Background(), "call")
	call.End()
	rec.Reset()
	opts := testOptions()
	opts.TracerProvider = tp
	// The egress client of production: injects traceparent from the request context.
	opts.HTTPClient = &http.Client{Transport: (&telemetry.OTel{}).Transport(nil)}
	return opts, rec, call.SpanContext()
}

func connectSpan(t *testing.T, rec *tracetest.SpanRecorder) (sdktrace.ReadOnlySpan, map[attribute.Key]attribute.Value) {
	t.Helper()
	ended := rec.Ended()
	if len(ended) != 1 || ended[0].Name() != SpanConnect {
		t.Fatalf("spans %v, want one %s", ended, SpanConnect)
	}
	m := map[attribute.Key]attribute.Value{}
	for _, kv := range ended[0].Attributes() {
		m[kv.Key] = kv.Value
		if v := kv.Value.String(); strings.Contains(v, "127.0.0.1") || strings.Contains(v, "token") || strings.Contains(v, "/media") {
			t.Errorf("attribute %s = %q carries the URL", kv.Key, v)
		}
	}
	return ended[0], m
}

func TestDialSpanAndTraceparent(t *testing.T) {
	cs := newConsumerServer(t)
	opts, rec, callSC := tracedOptions(t)
	opts.Reconnect = true
	ctx := trace.ContextWithSpanContext(context.Background(), callSC)
	c, err := Dial(ctx, cs.url()+"/media/8812?token=abc", opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.fail(ErrStopped); <-c.Done() })
	cs.peer()
	s, a := connectSpan(t, rec)
	if s.SpanKind() != trace.SpanKindClient || s.Parent().SpanID() != callSC.SpanID() || s.SpanContext().TraceID() != callSC.TraceID() {
		t.Errorf("span kind %v parent %v, want a client child of %v", s.SpanKind(), s.Parent(), callSC)
	}
	if a["outcome"].AsString() != OutcomeOpen || !a["reconnect"].AsBool() || a["call_id"].AsString() != testCallID {
		t.Errorf("attributes %v", s.Attributes())
	}
	if _, ok := a["server.address"]; ok {
		t.Error("server.address for an IP literal host")
	}
	if s.Status().Code == codes.Error {
		t.Errorf("status %v for an open socket", s.Status())
	}
	if got, want := cs.header("traceparent"), telemetry.FormatTraceParent(s.SpanContext()); got != want {
		t.Errorf("upgrade traceparent %q, want the connect span's %q", got, want)
	}
}

func TestDialSpanFailures(t *testing.T) {
	cs := newConsumerServer(t)
	stall := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-stall }))
	t.Cleanup(func() { close(stall); slow.Close() })
	tests := []struct {
		name    string
		url     string
		mutate  func(*Options)
		outcome string
		status  int64
	}{
		{"refused", cs.url() + "/media", func(o *Options) { o.Secrets = []core.Secret{"wrong"} }, OutcomeRefused, 401},
		{"timeout", "ws" + strings.TrimPrefix(slow.URL, "http") + "/media", func(o *Options) { o.DialTimeout = 50 * time.Millisecond }, OutcomeTimeout, 0},
		{"bad url", "wss://u:p@example.com/media", nil, OutcomeError, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			opts, rec, _ := tracedOptions(t)
			if tc.mutate != nil {
				tc.mutate(&opts)
			}
			if _, err := Dial(context.Background(), tc.url, opts); err == nil {
				t.Fatal("dial succeeded")
			}
			s, a := connectSpan(t, rec)
			if a["outcome"].AsString() != tc.outcome || a["http.response.status_code"].AsInt64() != tc.status || a["reconnect"].AsBool() {
				t.Errorf("attributes %v", s.Attributes())
			}
			if s.Status().Code != codes.Error {
				t.Errorf("status %v", s.Status())
			}
			if s.Parent().IsValid() {
				t.Errorf("parent %v, want a root", s.Parent())
			}
		})
	}
	if got := serverAddress("wss://Media.Example.com:443/x?token=1"); got != "media.example.com" {
		t.Errorf("serverAddress = %q", got)
	}
}

func TestDialWithoutTracerPassesCallerContext(t *testing.T) {
	cs := newConsumerServer(t)
	opts, _, callSC := tracedOptions(t)
	opts.TracerProvider = nil
	c, err := Dial(trace.ContextWithSpanContext(context.Background(), callSC), cs.url()+"/media", opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.fail(ErrStopped); <-c.Done() })
	cs.peer()
	// The caller's span context still flows (the transport would inject it); no span of ours.
	if got, want := cs.header("traceparent"), telemetry.FormatTraceParent(callSC); got != want {
		t.Errorf("traceparent %q, want the caller's %q", got, want)
	}
}
