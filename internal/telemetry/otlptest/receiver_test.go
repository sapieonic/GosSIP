package otlptest

import (
	"bytes"
	"context"
	"net/http"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	otellog "go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

const scope = "otlptest"

var res = resource.NewSchemaless(attribute.String("service.name", "gossip-test"))

func TestReceiverTraces(t *testing.T) {
	r := NewReceiver(t)
	exp, err := otlptracehttp.New(t.Context(),
		otlptracehttp.WithEndpointURL(r.URL()+"/base/v1/traces"),
		otlptracehttp.WithHTTPClient(r.HTTPClient()),
		otlptracehttp.WithCompression(otlptracehttp.GzipCompression),
		otlptracehttp.WithHeaders(map[string]string{"Authorization": "Basic dGVzdA=="}),
	)
	if err != nil {
		t.Fatal(err)
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp), sdktrace.WithResource(res))
	_, span := tp.Tracer(scope).Start(t.Context(), "probe")
	span.SetAttributes(attribute.String("marker", "needle-123"))
	span.End()
	if err := tp.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}

	spans := r.Spans()
	if len(spans) != 1 || spans[0].GetName() != "probe" {
		t.Fatalf("spans = %v, want one named probe", spans)
	}
	rs := r.ResourceSpans()
	if len(rs) != 1 || rs[0].GetResource().GetAttributes()[0].GetValue().GetStringValue() != "gossip-test" {
		t.Fatalf("resource spans = %v", rs)
	}
	if !anyContains(r.Raw(), "needle-123") {
		t.Fatal("raw bodies do not hold the attribute value (gzip not decoded?)")
	}
	if h := r.Headers(); len(h) != 1 || h[0].Get("Authorization") != "Basic dGVzdA==" {
		t.Fatalf("headers = %v", h)
	}
}

func TestReceiverLogs(t *testing.T) {
	r := NewReceiver(t)
	exp, err := otlploghttp.New(t.Context(),
		otlploghttp.WithEndpointURL(r.URL()+"/v1/logs"),
		otlploghttp.WithHTTPClient(r.HTTPClient()),
	)
	if err != nil {
		t.Fatal(err)
	}
	lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewSimpleProcessor(exp)), sdklog.WithResource(res))
	var rec otellog.Record
	rec.SetBody(attribute.StringValue("hello"))
	rec.SetSeverity(otellog.SeverityInfo)
	lp.Logger(scope).Emit(t.Context(), rec)
	if err := lp.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	logs := r.LogRecords()
	if len(logs) != 1 || logs[0].GetBody().GetStringValue() != "hello" {
		t.Fatalf("log records = %v", logs)
	}
	if len(r.ResourceLogs()) != 1 {
		t.Fatalf("resource logs = %v", r.ResourceLogs())
	}
}

func TestReceiverMetrics(t *testing.T) {
	r := NewReceiver(t)
	exp, err := otlpmetrichttp.New(t.Context(),
		otlpmetrichttp.WithEndpointURL(r.URL()+"/v1/metrics"),
		otlpmetrichttp.WithHTTPClient(r.HTTPClient()),
	)
	if err != nil {
		t.Fatal(err)
	}
	reader := sdkmetric.NewPeriodicReader(exp, sdkmetric.WithInterval(time.Hour))
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader), sdkmetric.WithResource(res))
	c, err := mp.Meter(scope).Int64Counter("probe_total")
	if err != nil {
		t.Fatal(err)
	}
	c.Add(t.Context(), 3)
	if err := mp.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, rm := range r.Metrics() {
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				names = append(names, m.GetName())
			}
		}
	}
	if len(names) != 1 || names[0] != "probe_total" {
		t.Fatalf("metric names = %v", names)
	}
}

func TestReceiverStatus(t *testing.T) {
	r := NewReceiver(t)
	r.SetStatus(http.StatusBadRequest) // not retried by the exporter
	exp, err := otlptracehttp.New(t.Context(),
		otlptracehttp.WithEndpointURL(r.URL()+"/v1/traces"),
		otlptracehttp.WithHTTPClient(r.HTTPClient()),
	)
	if err != nil {
		t.Fatal(err)
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithResource(res))
	_, span := tp.Tracer(scope).Start(t.Context(), "refused")
	span.End()
	ro := span.(sdktrace.ReadOnlySpan)
	if err := exp.ExportSpans(t.Context(), []sdktrace.ReadOnlySpan{ro}); err == nil {
		t.Fatal("export to a 400 receiver succeeded")
	}
	if len(r.Spans()) != 0 || len(r.Raw()) != 1 {
		t.Fatalf("spans = %d, raw = %d; want 0, 1", len(r.Spans()), len(r.Raw()))
	}
}

func TestReceiverBlackhole(t *testing.T) {
	r := NewReceiver(t)
	r.SetBlackhole(true)
	exp, err := otlptracehttp.New(t.Context(),
		otlptracehttp.WithEndpointURL(r.URL()+"/v1/traces"),
		otlptracehttp.WithHTTPClient(r.HTTPClient()),
		otlptracehttp.WithRetry(otlptracehttp.RetryConfig{Enabled: false}),
	)
	if err != nil {
		t.Fatal(err)
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithResource(res))
	_, span := tp.Tracer(scope).Start(t.Context(), "lost")
	span.End()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := exp.ExportSpans(ctx, []sdktrace.ReadOnlySpan{span.(sdktrace.ReadOnlySpan)}); err == nil {
		t.Fatal("export to a blackhole succeeded")
	}
	r.WaitFor(t, time.Second, func() bool { return len(r.Raw()) == 1 })
	if len(r.Spans()) != 0 {
		t.Fatal("blackholed spans were decoded")
	}
}

func anyContains(bodies [][]byte, s string) bool {
	for _, b := range bodies {
		if bytes.Contains(b, []byte(s)) {
			return true
		}
	}
	return false
}
