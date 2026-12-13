package telemetry

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	otellog "go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/trace"
)

func TestNilOTelIsSafeAndNoop(t *testing.T) {
	var o *OTel
	ctx := t.Context()
	if o.Enabled() || o.LogsEnabled() {
		t.Fatal("nil OTel reports enabled")
	}
	_, span := o.Tracer().Start(ctx, "x")
	if span.IsRecording() || span.SpanContext().IsValid() {
		t.Fatal("nil OTel tracer records")
	}
	span.End()
	if o.TracerProvider() == nil || o.LoggerProvider() == nil {
		t.Fatal("nil OTel returned a nil provider")
	}
	if o.LoggerProvider().Logger(ScopeName).Enabled(ctx, otellog.EnabledParameters{}) {
		t.Fatal("nil OTel logger is enabled")
	}
	if o.MetricReader() != nil {
		t.Fatal("nil OTel has a metric reader")
	}
	if o.Traces() != nil {
		t.Fatal("nil OTel has a tracer provider")
	}
	if o.Resource() == nil || o.Resource().Len() != 0 {
		t.Fatal("nil OTel resource is not empty")
	}
	if f := o.Propagator().Fields(); len(f) != 0 {
		t.Fatalf("nil OTel propagator fields = %v, want none", f)
	}
	rt := http.DefaultTransport
	if o.Transport(rt) != rt {
		t.Fatal("nil OTel Transport wrapped its argument")
	}
	if o.Transport(nil) != nil {
		t.Fatal("nil OTel Transport(nil) is not nil")
	}
	if o.Stats() != nil {
		t.Fatal("nil OTel Stats is not nil")
	}
	o.SetWarnLogger(slog.New(slog.DiscardHandler), io.Discard)
	if err := o.ForceFlush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := o.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if err := o.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	InstallErrorHandler(nil)
}

// TestNewOTelDisabledBuildsNothing pins the switch (mutation guard M30).
func TestNewOTelDisabledBuildsNothing(t *testing.T) {
	o, err := NewOTel(t.Context(), OTelOptions{Enabled: false, Endpoint: "http://127.0.0.1:1", Traces: true, Metrics: true, Logs: true})
	if err != nil || o != nil {
		t.Fatalf("NewOTel(disabled) = %v, %v; want nil, nil", o, err)
	}
}

func TestDeploymentFromServiceName(t *testing.T) {
	for name, want := range map[string]string{
		"gossip":           "production",
		"gossip-Staging":   "staging",
		"gossip-Dedicated": "dedicated",
		"gossip-dev":       "development",
		"":                 "development",
		"other":            "development",
	} {
		if got := DeploymentFromServiceName(name); got != want {
			t.Errorf("DeploymentFromServiceName(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestTransportInjectsWithoutOverwriting(t *testing.T) {
	var (
		mu   sync.Mutex
		seen []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("traceparent"))
		mu.Unlock()
	}))
	defer srv.Close()
	o := &OTel{}
	client := &http.Client{Transport: o.Transport(srv.Client().Transport)}
	sc := testSpanContext(t, true)
	ctx := trace.ContextWithSpanContext(context.Background(), sc)

	do := func(ctx context.Context, preset string) *http.Request {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		if preset != "" {
			req.Header.Set("traceparent", preset)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return req
	}
	req := do(ctx, "")
	if req.Header.Get("traceparent") != "" {
		t.Fatal("Transport modified the caller's request")
	}
	preset := "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	do(ctx, preset)
	do(context.Background(), "")
	want := []string{FormatTraceParent(sc), preset, ""}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != len(want) {
		t.Fatalf("seen %v, want %v", seen, want)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Errorf("request %d traceparent = %q, want %q", i, seen[i], want[i])
		}
	}
}

// Tracer returns TracerProvider().Tracer(ScopeName).
func (o *OTel) Tracer() trace.Tracer { return o.TracerProvider().Tracer(ScopeName) }
