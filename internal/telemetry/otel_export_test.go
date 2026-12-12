package telemetry

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"

	"github.com/sapieonic/gossip/internal/telemetry/otlptest"
)

const testAuth = "Basic dGVzdC1pbnN0YW5jZTp0ZXN0LXRva2VuLXNlY3JldA=="

func testOTelOptions(r *otlptest.Receiver) OTelOptions {
	return OTelOptions{
		Enabled:  true,
		Endpoint: r.URL() + "/otlp/",
		Headers:  map[string]string{"Authorization": testAuth},
		Traces:   true, Metrics: true, Logs: true,
		Resource: ResourceOptions{
			ServiceName: "gossip-Staging", ServiceVersion: "1.2.3", InstanceID: "boot_TEST",
			Attributes: map[string]string{"cloud.region": "eu-west-1"},
		},
		MetricInterval: time.Hour,
		SpanInterval:   time.Hour,
		LogInterval:    time.Hour,
		ExportTimeout:  2 * time.Second,
		HTTPClient:     r.HTTPClient(),
	}
}

func newTestOTel(t *testing.T, o OTelOptions) *OTel {
	t.Helper()
	ot, err := NewOTel(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	if ot == nil {
		t.Fatal("NewOTel(enabled) = nil")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = ot.Shutdown(ctx)
	})
	return ot
}

func resAttrs(r *resourcepb.Resource) map[string]string {
	out := map[string]string{}
	for _, kv := range r.GetAttributes() {
		out[kv.GetKey()] = kv.GetValue().GetStringValue()
	}
	return out
}

// Spans, metrics and logs reach an OTLP/HTTP receiver under one resource, with the
// configured headers, on the endpoint's path.
func TestOTelExportsEverySignal(t *testing.T) {
	r := otlptest.NewReceiver(t)
	o := newTestOTel(t, testOTelOptions(r))
	if !o.Enabled() || !o.LogsEnabled() || o.MetricReader() == nil {
		t.Fatal("signals missing")
	}
	m, err := New(Options{Readers: []sdkmetric.Reader{o.MetricReader()}, Resource: o.Resource()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Shutdown(context.Background()) }()
	m.BuildInfo("1.2.3")

	_, span := o.Tracer().Start(t.Context(), "test.span")
	span.End()
	var rec otellog.Record
	rec.SetBody(attribute.StringValue("hello"))
	rec.SetSeverity(otellog.SeverityInfo)
	o.LoggerProvider().Logger(ScopeName).Emit(t.Context(), rec)

	if err := o.ForceFlush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := len(r.Spans()); n != 1 {
		t.Fatalf("%d spans", n)
	}
	if n := len(r.LogRecords()); n != 1 {
		t.Fatalf("%d log records", n)
	}
	if len(r.Metrics()) == 0 {
		t.Fatal("no metrics")
	}
	found := false
	for _, rm := range r.Metrics() {
		for _, sm := range rm.GetScopeMetrics() {
			for _, mt := range sm.GetMetrics() {
				found = found || mt.GetName() == "gossip_build_info"
			}
		}
	}
	if !found {
		t.Error("gossip_build_info not exported")
	}
	for _, res := range []*resourcepb.Resource{r.ResourceSpans()[0].GetResource(), r.ResourceLogs()[0].GetResource(), r.Metrics()[0].GetResource()} {
		a := resAttrs(res)
		for k, want := range map[string]string{
			"service.name": "gossip-Staging", "service.version": "1.2.3", "service.instance.id": "boot_TEST",
			"deployment.environment": "staging", "deployment.environment.name": "staging", "cloud.region": "eu-west-1",
		} {
			if a[k] != want {
				t.Errorf("resource %s = %q, want %q", k, a[k], want)
			}
		}
	}
	for _, h := range r.Headers() {
		if h.Get("Authorization") != testAuth {
			t.Errorf("Authorization = %q", h.Get("Authorization"))
		}
		if h.Get("Content-Type") != "application/x-protobuf" || h.Get("Content-Encoding") != "gzip" {
			t.Errorf("content type %q, encoding %q", h.Get("Content-Type"), h.Get("Content-Encoding"))
		}
	}
	stats := o.Stats()
	if len(stats) != 3 || stats[0].Signal != SignalTraces || stats[1].Signal != SignalMetrics || stats[2].Signal != SignalLogs {
		t.Fatalf("stats %+v", stats)
	}
	if stats[0].Exported != 1 || stats[2].Exported != 1 || stats[1].Exported == 0 || stats[1].Queued != -1 {
		t.Errorf("stats %+v", stats)
	}
}

// The endpoint's path is kept and the signal path appended to it.
func TestSignalURL(t *testing.T) {
	for _, c := range []struct{ base, sig, want string }{
		{"https://otlp.example.net/otlp", SignalTraces, "https://otlp.example.net/otlp/v1/traces"},
		{"https://otlp.example.net/otlp/", SignalLogs, "https://otlp.example.net/otlp/v1/logs"},
		{"https://otlp.example.net", SignalMetrics, "https://otlp.example.net/v1/metrics"},
		{"http://127.0.0.1:4318/", SignalTraces, "http://127.0.0.1:4318/v1/traces"},
	} {
		got, err := signalURL(c.base, c.sig)
		if err != nil || got != c.want {
			t.Errorf("signalURL(%q, %q) = %q, %v; want %q", c.base, c.sig, got, err, c.want)
		}
	}
	if _, err := signalURL("not a url", SignalTraces); err == nil {
		t.Error("bad endpoint accepted")
	}
}

func TestBuildResource(t *testing.T) {
	res, err := buildResource(t.Context(), ResourceOptions{
		ServiceName: "gossip", ServiceVersion: "v9", InstanceID: "boot_X",
		Attributes: map[string]string{
			"service.name": "evil", "service.version": "evil", "service.instance.id": "evil",
			"team": "voice",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	a := map[string]string{}
	for _, kv := range res.Attributes() {
		a[string(kv.Key)] = kv.Value.String()
	}
	for k, want := range map[string]string{
		"service.name": "gossip", "service.version": "v9", "service.instance.id": "boot_X",
		"deployment.environment": "production", "deployment.environment.name": "production",
		"team": "voice", "host.arch": hostArch(runtime.GOARCH), "os.type": runtime.GOOS,
		"telemetry.sdk.language": "go",
	} {
		if a[k] != want {
			t.Errorf("%s = %q, want %q", k, a[k], want)
		}
	}
	if a["host.name"] == "" {
		t.Error("no host.name")
	}
	if _, ok := a["service.namespace"]; ok {
		t.Error("service.namespace set")
	}

	// A deployment environment in the extra attributes is used for both keys.
	res, err = buildResource(t.Context(), ResourceOptions{ServiceName: "gossip-x", Attributes: map[string]string{"deployment.environment.name": "qa"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"deployment.environment", "deployment.environment.name"} {
		if v, _ := res.Set().Value(attribute.Key(k)); v.AsString() != "qa" {
			t.Errorf("%s = %q, want qa", k, v.AsString())
		}
	}
	res, err = buildResource(t.Context(), ResourceOptions{ServiceName: "gossip-Dedicated", Environment: "special"})
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := res.Set().Value(attribute.Key("deployment.environment")); v.AsString() != "special" {
		t.Errorf("explicit environment = %q", v.AsString())
	}
	if _, err := buildResource(t.Context(), ResourceOptions{}); err == nil {
		t.Error("empty service name accepted")
	}
}

func TestHostArch(t *testing.T) {
	for in, want := range map[string]string{"amd64": "amd64", "arm64": "arm64", "386": "x86", "arm": "arm32", "ppc64le": "ppc64", "s390x": "s390x"} {
		if got := hostArch(in); got != want {
			t.Errorf("hostArch(%s) = %s, want %s", in, got, want)
		}
	}
}

func TestNewSampler(t *testing.T) {
	for _, c := range []struct {
		o    SamplerOptions
		want string
	}{
		{SamplerOptions{Name: "always_on"}, "AlwaysOnSampler"},
		{SamplerOptions{Name: "always_off"}, "AlwaysOffSampler"},
		{SamplerOptions{Name: "traceidratio", Arg: 0.25}, "TraceIDRatioBased{0.25}"},
		{SamplerOptions{Name: "traceidratio", Arg: math.NaN()}, "TraceIDRatioBased{1}"},
		{SamplerOptions{Name: "parentbased_always_on"}, "ParentBased{root:AlwaysOnSampler"},
		{SamplerOptions{Name: "parentbased_always_off"}, "ParentBased{root:AlwaysOffSampler"},
		{SamplerOptions{Name: "parentbased_traceidratio", Arg: 0.5}, "ParentBased{root:TraceIDRatioBased{0.5}"},
		{SamplerOptions{}, "ParentBased{root:TraceIDRatioBased{1}"},
	} {
		s, err := newSampler(c.o)
		if err != nil {
			t.Errorf("%+v: %v", c.o, err)
			continue
		}
		if !strings.HasPrefix(s.Description(), c.want) {
			t.Errorf("%+v: %s, want %s…", c.o, s.Description(), c.want)
		}
	}
	for _, o := range []SamplerOptions{{Name: "jaeger_remote"}, {Name: "traceidratio", Arg: 1.5}, {Name: "traceidratio", Arg: -0.1}} {
		if _, err := newSampler(o); err == nil {
			t.Errorf("%+v accepted", o)
		}
	}
}

// The parent-based default follows a remote parent's sampled flag.
func TestDefaultSamplerFollowsParent(t *testing.T) {
	r := otlptest.NewReceiver(t)
	opts := testOTelOptions(r)
	opts.Metrics, opts.Logs = false, false
	o := newTestOTel(t, opts)
	for _, sampled := range []bool{true, false} {
		sc := testSpanContext(t, sampled)
		ctx := trace.ContextWithRemoteSpanContext(t.Context(), sc)
		_, span := o.Tracer().Start(ctx, "child")
		if span.SpanContext().IsSampled() != sampled {
			t.Errorf("parent sampled=%v, child sampled=%v", sampled, span.SpanContext().IsSampled())
		}
		span.End()
	}
}

func TestClassifyExportFailures(t *testing.T) {
	for _, c := range []struct {
		status    int
		blackhole bool
		want      string
	}{
		{status: http.StatusUnauthorized, want: FailureRejected},
		{status: http.StatusBadRequest, want: FailureRejected},
		{status: http.StatusTooManyRequests, want: FailureUnavailable},
		{status: http.StatusServiceUnavailable, want: FailureUnavailable},
		{status: http.StatusInternalServerError, want: FailureUnavailable},
		{blackhole: true, want: FailureTimeout},
	} {
		t.Run(fmt.Sprintf("%d-%v", c.status, c.blackhole), func(t *testing.T) {
			r := otlptest.NewReceiver(t)
			r.SetStatus(c.status)
			r.SetBlackhole(c.blackhole)
			opts := testOTelOptions(r)
			opts.ExportTimeout = 300 * time.Millisecond
			o := newTestOTel(t, opts)
			m, err := New(Options{Readers: []sdkmetric.Reader{o.MetricReader()}, Resource: o.Resource()})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = m.Shutdown(context.Background()) }()
			var logBuf syncWriter
			o.SetWarnLogger(slog.New(slog.NewJSONHandler(&logBuf, nil)), nil)

			_, span := o.Tracer().Start(t.Context(), "x")
			span.End()
			var rec otellog.Record
			rec.SetBody(attribute.StringValue("hello"))
			o.LoggerProvider().Logger(ScopeName).Emit(t.Context(), rec)
			_ = o.ForceFlush(t.Context())

			for _, s := range o.Stats() {
				if s.Failures[c.want] != 1 {
					t.Errorf("%s failures %v, want one %s", s.Signal, s.Failures, c.want)
				}
				if s.Signal != SignalMetrics && s.Dropped[DropExportFailed] != 1 {
					t.Errorf("%s dropped %v", s.Signal, s.Dropped)
				}
			}
			out := logBuf.String()
			if n := strings.Count(out, `"msg":"telemetry export failing"`); n != 3 {
				t.Errorf("%d failing lines:\n%s", n, out)
			}
			if strings.Contains(out, "dGVzdC1pbnN0YW5jZTp0ZXN0LXRva2VuLXNlY3JldA") {
				t.Error("a warning holds the header value")
			}
		})
	}
}

func TestClassifyExportErrorTexts(t *testing.T) {
	for text, want := range map[string]string{
		"failed to send logs to https://h/v1/logs: 403 Forbidden (body: x)":         FailureRejected,
		"failed to send metrics to https://h/v1/metrics: 502 Bad Gateway (body: x)": FailureUnavailable,
		"failed to send to https://h/v1/traces: 429 Too Many Requests (body: x)":    FailureUnavailable,
		"context deadline exceeded: retry-able request failure: body: (empty)":      FailureUnavailable,
		"max retry time elapsed: retry-able request failure: connection reset":      FailureUnavailable,
		"exporter export timeout: retry-able request failure: something":            FailureTimeout,
		"something odd": FailureOther,
	} {
		if got := classifyExportError(errors.New(text)); got != want {
			t.Errorf("%q → %s, want %s", text, got, want)
		}
	}
	if got := classifyExportError(fmt.Errorf("x: %w", context.DeadlineExceeded)); got != FailureTimeout {
		t.Errorf("deadline → %s", got)
	}
	if got := classifyExportError(nil); got != FailureOther {
		t.Errorf("nil → %s", got)
	}
}

// Connection refused is unavailable.
func TestClassifyConnectionRefused(t *testing.T) {
	r := otlptest.NewReceiver(t)
	opts := testOTelOptions(r)
	opts.Endpoint = "http://127.0.0.1:1"
	opts.HTTPClient = nil
	opts.Metrics, opts.Logs = false, false
	opts.ExportTimeout = 300 * time.Millisecond
	o := newTestOTel(t, opts)
	_, span := o.Tracer().Start(t.Context(), "x")
	span.End()
	_ = o.ForceFlush(t.Context())
	if s := o.Stats()[0]; s.Failures[FailureUnavailable] != 1 {
		t.Errorf("failures %v", s.Failures)
	}
}

type syncWriter struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *syncWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

// Warnings are rate limited per signal, carry the counts since the last line, never a
// header value, and are followed by "recovered"; stderr gets them too when set.
func TestExportWarnings(t *testing.T) {
	var logBuf, errBuf syncWriter
	now := time.Unix(1_700_000_000, 0)
	o := &OTel{signals: map[string]*signalState{}, secrets: headerSecrets(map[string]string{"Authorization": testAuth}),
		now: func() time.Time { return now }}
	st := &signalState{signal: SignalLogs}
	o.signals[SignalLogs] = st
	o.SetWarnLogger(slog.New(slog.NewJSONHandler(&logBuf, nil)), &errBuf)

	fail := errors.New("failed to send logs to https://h/v1/logs: 403 Forbidden (body: bad credential " + testAuth + ")")
	for range 3 {
		st.drop(DropExportFailed, 2)
		o.exportFailed(st, fail)
	}
	if n := strings.Count(logBuf.String(), "telemetry export failing"); n != 1 {
		t.Fatalf("%d failing lines in the first minute:\n%s", n, logBuf.String())
	}
	now = now.Add(61 * time.Second)
	o.exportFailed(st, fail)
	out := logBuf.String()
	if n := strings.Count(out, "telemetry export failing"); n != 2 {
		t.Fatalf("%d failing lines after a minute:\n%s", n, out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for _, want := range []string{`"component":"logs"`, `"reason":"rejected"`, `"failures":3`, `"dropped":4`, `"level":"WARN"`} {
		if !strings.Contains(lines[1], want) {
			t.Errorf("second line lacks %s: %s", want, lines[1])
		}
	}
	if !strings.Contains(lines[0], `"failures":1`) || !strings.Contains(lines[0], `"dropped":2`) {
		t.Errorf("first line: %s", lines[0])
	}
	o.exportSucceeded(st, 5)
	o.exportSucceeded(st, 5)
	if n := strings.Count(logBuf.String(), "telemetry export recovered"); n != 1 {
		t.Errorf("%d recovered lines", n)
	}
	for _, b := range []string{logBuf.String(), errBuf.String()} {
		if strings.Contains(b, "dGVzdC1pbnN0YW5jZTp0ZXN0LXRva2VuLXNlY3JldA") || strings.Contains(b, testAuth) {
			t.Errorf("header value in a warning: %s", b)
		}
		if !strings.Contains(b, "[REDACTED]") {
			t.Errorf("no redaction marker: %s", b)
		}
	}
	if strings.Count(errBuf.String(), "\n") != 3 {
		t.Errorf("stderr: %s", errBuf.String())
	}
	if st.stats().Exported != 10 {
		t.Error("exported not counted")
	}
}

// SDK errors from the global handler are counted once: the metric exporter's own errors
// are already counted, the reader's "not registered" is not a failure.
func TestHandleError(t *testing.T) {
	o := &OTel{signals: map[string]*signalState{SignalTraces: {signal: SignalTraces}, SignalMetrics: {signal: SignalMetrics}}}
	o.handleError(countedError{errors.New("failed to send metrics to x: 503 Service Unavailable")})
	o.handleError(fmt.Errorf("collect: %w", sdkmetric.ErrReaderNotRegistered))
	o.handleError(nil)
	if s := sum(o.signals[SignalMetrics].failures[:]) + sum(o.signals[SignalTraces].failures[:]); s != 0 {
		t.Fatalf("%d failures counted", s)
	}
	o.handleError(errors.New("metric export: boom"))
	o.handleError(errors.New("span: boom"))
	o.handleError(errors.New("log: boom")) // logs off: counted on traces
	if got := o.signals[SignalMetrics].failures[3].Load(); got != 1 {
		t.Errorf("metrics other failures %d", got)
	}
	if got := sum(o.signals[SignalTraces].failures[:]); got != 2 {
		t.Errorf("traces failures %d", got)
	}
	var nilO *OTel
	nilO.handleError(errors.New("x"))
}

// The SDK's own OTEL_* environment changes nothing: every option is given in code.
func TestOTelOptionsWinOverEnvironment(t *testing.T) {
	r := otlptest.NewReceiver(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://127.0.0.1:1/x")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "x-from-env=1")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", "x-from-env=1")
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/json")
	t.Setenv("OTEL_EXPORTER_OTLP_COMPRESSION", "none")
	t.Setenv("OTEL_SERVICE_NAME", "from-env")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.name=from-env,deployment.environment=from-env")
	t.Setenv("OTEL_TRACES_SAMPLER", "always_off")
	t.Setenv("OTEL_BSP_MAX_QUEUE_SIZE", "1")
	t.Setenv("OTEL_SPAN_ATTRIBUTE_COUNT_LIMIT", "1")
	opts := testOTelOptions(r)
	opts.Metrics, opts.Logs = false, false
	o := newTestOTel(t, opts)
	_, span := o.Tracer().Start(t.Context(), "x")
	span.SetAttributes(attribute.Key("a").String("1"), attribute.Key("b").String("2"))
	span.End()
	if err := o.ForceFlush(t.Context()); err != nil {
		t.Fatal(err)
	}
	spans := r.Spans()
	if len(spans) != 1 {
		t.Fatalf("%d spans (sampler or endpoint from the environment?)", len(spans))
	}
	if n := len(spans[0].GetAttributes()); n != 2 {
		t.Errorf("%d span attributes", n)
	}
	a := resAttrs(r.ResourceSpans()[0].GetResource())
	if a["service.name"] != "gossip-Staging" || a["deployment.environment"] != "staging" {
		t.Errorf("resource %v", a)
	}
	for _, h := range r.Headers() {
		if h.Get("X-From-Env") != "" || h.Get("Content-Encoding") != "gzip" {
			t.Errorf("headers %v", h)
		}
	}
}

// A record made inside a span is exported with its trace and span ids; Shutdown sends
// what is queued and is idempotent.
func TestOTelShutdownFlushes(t *testing.T) {
	r := otlptest.NewReceiver(t)
	o := newTestOTel(t, testOTelOptions(r))
	ctx, span := o.Tracer().Start(t.Context(), "parent")
	var rec otellog.Record
	rec.SetBody(attribute.StringValue("inside"))
	o.LoggerProvider().Logger(ScopeName).Emit(ctx, rec)
	span.End()
	if err := o.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := o.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(r.Spans()) != 1 || len(r.LogRecords()) != 1 {
		t.Fatalf("%d spans, %d logs", len(r.Spans()), len(r.LogRecords()))
	}
	if !bytes.Equal(r.LogRecords()[0].GetTraceId(), r.Spans()[0].GetTraceId()) {
		t.Error("log record lacks the span's trace id")
	}
}

// With the collector black-holed, Shutdown returns within its budget and counts what it
// could not send.
func TestOTelShutdownWithinBudget(t *testing.T) {
	r := otlptest.NewReceiver(t)
	r.SetBlackhole(true)
	opts := testOTelOptions(r)
	opts.ExportTimeout = 10 * time.Second
	o := newTestOTel(t, opts)
	for range 5 {
		_, span := o.Tracer().Start(t.Context(), "x")
		span.End()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_ = o.Shutdown(ctx)
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("Shutdown took %s with a 300ms budget", d)
	}
	if s := o.Stats()[0]; s.Dropped[DropShutdown] != 5 {
		t.Errorf("traces %+v", s)
	}
}

// A test exporter replaces the OTLP/HTTP one.
func TestOTelTestExporters(t *testing.T) {
	rec := &recordingSpanExporter{}
	o := newTestOTel(t, OTelOptions{Enabled: true, Traces: true, SpanExporter: rec, Resource: ResourceOptions{ServiceName: "gossip"}})
	_, span := o.Tracer().Start(t.Context(), "x")
	span.End()
	if err := o.ForceFlush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rec.count() != 1 {
		t.Errorf("%d spans", rec.count())
	}
	if o.LogsEnabled() || o.MetricReader() != nil || len(o.Stats()) != 1 {
		t.Error("signals that are off were built")
	}
}

type recordingSpanExporter struct {
	mu    sync.Mutex
	spans int
}

func (e *recordingSpanExporter) ExportSpans(_ context.Context, s []sdktrace.ReadOnlySpan) error {
	e.mu.Lock()
	e.spans += len(s)
	e.mu.Unlock()
	return nil
}
func (e *recordingSpanExporter) Shutdown(context.Context) error { return nil }
func (e *recordingSpanExporter) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.spans
}

func TestNewOTelRefusesBadOptions(t *testing.T) {
	for _, o := range []OTelOptions{
		{Enabled: true, Traces: true, Endpoint: "https://h", Resource: ResourceOptions{}},
		{Enabled: true, Traces: true, Endpoint: "https://h", Resource: ResourceOptions{ServiceName: "g"}, Sampler: SamplerOptions{Name: "xray"}},
		{Enabled: true, Traces: true, Endpoint: "::bad", Resource: ResourceOptions{ServiceName: "g"}, Headers: map[string]string{"A": "secret-value-1"}},
	} {
		ot, err := NewOTel(t.Context(), o)
		if err == nil || ot != nil {
			t.Errorf("%+v accepted", o)
			continue
		}
		if strings.Contains(err.Error(), "secret-value-1") {
			t.Errorf("error holds a header value: %v", err)
		}
	}
}

// The Prometheus page is byte-identical with the OTLP reader and the resource attached.
func TestPrometheusPageUnchangedByOTLP(t *testing.T) {
	page := func(opts Options) string {
		m, err := New(opts)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = m.Shutdown(context.Background()) }()
		touchAll(m)
		req, _ := http.NewRequest(http.MethodGet, "/metrics", nil)
		rw := &bufferResponse{header: http.Header{}}
		m.Handler().ServeHTTP(rw, req)
		return withoutRuntimeValues(rw.body.String())
	}
	res, err := buildResource(t.Context(), ResourceOptions{ServiceName: "gossip", ServiceVersion: "1", InstanceID: "boot_X"})
	if err != nil {
		t.Fatal(err)
	}
	plain := page(Options{})
	with := page(Options{Readers: []sdkmetric.Reader{sdkmetric.NewManualReader()}, Resource: res})
	if plain != with {
		t.Errorf("Prometheus page changed with the OTLP reader:\n--- without\n%s\n--- with\n%s", plain, with)
	}
	if strings.Contains(with, "target_info") || strings.Contains(with, "boot_X") {
		t.Error("resource shown on the Prometheus page")
	}
}

// withoutRuntimeValues drops the values of the process and Go runtime gauges, which change
// between two scrapes; their names and labels are still compared.
func withoutRuntimeValues(page string) string {
	lines := strings.Split(page, "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "gossip_go_") || strings.HasPrefix(l, "gossip_process_") {
			if j := strings.LastIndexByte(l, ' '); j > 0 {
				lines[i] = l[:j]
			}
		}
	}
	return strings.Join(lines, "\n")
}

type bufferResponse struct {
	header http.Header
	body   bytes.Buffer
}

func (b *bufferResponse) Header() http.Header         { return b.header }
func (b *bufferResponse) Write(p []byte) (int, error) { return b.body.Write(p) }
func (b *bufferResponse) WriteHeader(int)             {}

// headerSecrets covers the value, its escaped forms and the credential word.
func TestHeaderSecrets(t *testing.T) {
	o := &OTel{secrets: headerSecrets(map[string]string{"Authorization": "Basic abc+def/ghi==", "X-Short": "ab"})}
	for _, in := range []string{"Basic abc+def/ghi==", "token abc+def/ghi== here", "Basic%20abc%2Bdef%2Fghi%3D%3D"} {
		if got := o.scrub(in); strings.Contains(got, "abc+def") || strings.Contains(got, "abc%2Bdef") {
			t.Errorf("scrub(%q) = %q", in, got)
		}
	}
	if got := o.scrub("ab cd"); got != "[REDACTED] cd" {
		t.Errorf("short value: %q", got)
	}
}
