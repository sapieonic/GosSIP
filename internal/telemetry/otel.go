package telemetry

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/log"
	lognoop "go.opentelemetry.io/otel/log/noop"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// Signals and reasons (also label values of the export-health metrics).
const (
	SignalTraces  = "traces"
	SignalMetrics = "metrics"
	SignalLogs    = "logs"

	DropQueueFull    = "queue_full"
	DropExportFailed = "export_failed"
	DropShutdown     = "shutdown"

	FailureTimeout     = "timeout"
	FailureRejected    = "rejected"    // 4xx other than 429
	FailureUnavailable = "unavailable" // 429, 5xx, connection refused or reset
	FailureOther       = "other"
)

// OTelOptions configure NewOTel. internal/config produces them (app.OTelOptions(cfg,
// version, bootID)).
type OTelOptions struct {
	Enabled               bool              // false: NewOTel returns nil, nothing is built (mutation guard M30 in NewOTel)
	Endpoint              string            // base URL; /v1/traces, /v1/metrics, /v1/logs are appended to its path
	Headers               map[string]string // secret values: never logged, never in an error
	Traces, Metrics, Logs bool              // per-signal exporter on (OTEL_*_EXPORTER=otlp)
	Resource              ResourceOptions
	MetricInterval        time.Duration // 0: 60 s
	Sampler               SamplerOptions

	// Limits; zero values take the defaults of ADR 0032.
	SpanQueue, LogQueue int           // 4096, 4096
	MaxBatch            int           // 512
	SpanInterval        time.Duration // 5 s
	LogInterval         time.Duration // 2 s
	ExportTimeout       time.Duration // 10 s per request (metrics: 30 s per collection)

	// Tests: replace the OTLP/HTTP exporters (all three or none), or point them at a
	// receiver with a client of its own.
	SpanExporter   sdktrace.SpanExporter
	LogExporter    sdklog.Exporter
	MetricExporter sdkmetric.Exporter
	HTTPClient     *http.Client
}

// ResourceOptions describe the process in the OTel resource (ADR 0032 §3).
type ResourceOptions struct {
	ServiceName, ServiceVersion, InstanceID string
	Environment                             string            // "": DeploymentFromServiceName(ServiceName)
	Attributes                              map[string]string // OTEL_RESOURCE_ATTRIBUTES; never override the fields above
}

// SamplerOptions choose the trace sampler (ADR 0035).
type SamplerOptions struct {
	// Name is always_on, always_off, traceidratio, parentbased_always_on,
	// parentbased_always_off or parentbased_traceidratio ("" = the last).
	Name string
	// Arg is the ratio for the ratio samplers; NaN or unset → 1.0.
	Arg float64
}

// DeploymentFromServiceName derives deployment.environment from the service name:
// "gossip" → "production", "*-Staging" → "staging", "*-Dedicated" → "dedicated",
// anything else → "development".
func DeploymentFromServiceName(name string) string {
	switch {
	case name == "gossip":
		return "production"
	case strings.HasSuffix(name, "-Staging"):
		return "staging"
	case strings.HasSuffix(name, "-Dedicated"):
		return "dedicated"
	default:
		return "development"
	}
}

// SignalStats is one signal's cumulative export counters.
type SignalStats struct {
	Signal   string            // SignalTraces, SignalLogs or SignalMetrics
	Exported uint64            // spans, log records, metric data points accepted
	Dropped  map[string]uint64 // by Drop* reason; every reason present
	Failures map[string]uint64 // failed export requests by Failure* reason; every reason present
	Queued   int               // items waiting; -1 for metrics (no queue)
}

// OTel owns the tracer, logger and OTLP metric reader of one process. A nil *OTel is the
// disabled state: every method is safe and does nothing, providers are no-op.
type OTel struct {
	tp     *sdktrace.TracerProvider // nil: traces off
	lp     *sdklog.LoggerProvider   // nil: logs off
	reader sdkmetric.Reader         // nil: metrics off
	res    *resource.Resource

	warnMu sync.Mutex
	warn   *slog.Logger
	stderr io.Writer

	shutdownOnce sync.Once
	shutdownErr  error
}

// errNotBuilt is returned by NewOTel until the exporters exist (P1.2).
var errNotBuilt = errors.New("telemetry: OTLP export not built yet")

// NewOTel builds the OTLP pipeline described by o. It returns (nil, nil) when o.Enabled
// is false: nothing is built and the nil *OTel is the disabled state.
func NewOTel(_ context.Context, o OTelOptions) (*OTel, error) {
	if !o.Enabled { // guard:M30
		return nil, nil //nolint:nilnil // a nil *OTel is the documented disabled state
	}
	return nil, errNotBuilt
}

// Enabled reports whether OTLP export is on.
func (o *OTel) Enabled() bool { return o != nil }

// TracerProvider returns the tracer provider, or a no-op provider when o is nil or
// traces are off.
func (o *OTel) TracerProvider() trace.TracerProvider {
	if o == nil || o.tp == nil {
		return noop.NewTracerProvider()
	}
	return o.tp
}

// Tracer returns TracerProvider().Tracer(ScopeName).
func (o *OTel) Tracer() trace.Tracer { return o.TracerProvider().Tracer(ScopeName) }

// LoggerProvider returns the OTel logger provider, or a no-op provider when o is nil or
// logs are off.
func (o *OTel) LoggerProvider() log.LoggerProvider {
	if o == nil || o.lp == nil {
		return lognoop.NewLoggerProvider()
	}
	return o.lp
}

// LogsEnabled reports whether log records are exported over OTLP.
func (o *OTel) LogsEnabled() bool { return o != nil && o.lp != nil }

// MetricReader returns the periodic OTLP reader to add to the meter provider, or nil
// when o is nil or metrics are off.
func (o *OTel) MetricReader() sdkmetric.Reader {
	if o == nil {
		return nil
	}
	return o.reader
}

// Resource returns the process resource, or resource.Empty() when o is nil.
func (o *OTel) Resource() *resource.Resource {
	if o == nil || o.res == nil {
		return resource.Empty()
	}
	return o.res
}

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

// Stats returns the cumulative export counters of the enabled signals; nil when o is nil.
func (o *OTel) Stats() []SignalStats {
	if o == nil {
		return nil
	}
	return nil // no signal is built yet (P1.2)
}

// SetWarnLogger sets where export-health warnings go (ADR 0032 §7, ADR 0033 §6): l for
// the logger (never itself exporting over OTLP), stderr as the fallback.
func (o *OTel) SetWarnLogger(l *slog.Logger, stderr io.Writer) {
	if o == nil {
		return
	}
	o.warnMu.Lock()
	o.warn, o.stderr = l, stderr
	o.warnMu.Unlock()
}

// handleError receives errors from the OTel global error handler.
func (o *OTel) handleError(error) {}

// ForceFlush exports what is buffered in every signal.
func (o *OTel) ForceFlush(ctx context.Context) error {
	if o == nil {
		return nil
	}
	var errs []error
	if o.tp != nil {
		errs = append(errs, o.tp.ForceFlush(ctx))
	}
	if f, ok := o.reader.(interface{ ForceFlush(context.Context) error }); ok {
		errs = append(errs, f.ForceFlush(ctx))
	}
	if o.lp != nil {
		errs = append(errs, o.lp.ForceFlush(ctx))
	}
	return errors.Join(errs...)
}

// Shutdown stops traces, metrics (after a final collection) and logs, in that order,
// within ctx's deadline. It is idempotent and safe on a nil *OTel.
func (o *OTel) Shutdown(ctx context.Context) error {
	if o == nil {
		return nil
	}
	o.shutdownOnce.Do(func() {
		var errs []error
		if o.tp != nil {
			errs = append(errs, o.tp.Shutdown(ctx))
		}
		if o.reader != nil {
			errs = append(errs, o.reader.Shutdown(ctx))
		}
		if o.lp != nil {
			errs = append(errs, o.lp.Shutdown(ctx))
		}
		o.shutdownErr = errors.Join(errs...)
	})
	return o.shutdownErr
}

// InstallErrorHandler routes otel.Handle errors to o's failure counting and warnings.
// Process-wide: only cmd/gossip calls it. A nil o leaves the handler unchanged.
func InstallErrorHandler(o *OTel) {
	if o == nil {
		return
	}
	otel.SetErrorHandler(otel.ErrorHandlerFunc(o.handleError))
}
