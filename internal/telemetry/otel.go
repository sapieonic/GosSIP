package telemetry

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/log"
	lognoop "go.opentelemetry.io/otel/log/noop"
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

	signals map[string]*signalState // the enabled signals; fixed after NewOTel
	secrets []string                // header values, scrubbed from warnings
	now     func() time.Time        // nil: time.Now (tests set it)

	warnMu    sync.Mutex
	warn      *slog.Logger
	stderrLog *slog.Logger

	shutdownOnce sync.Once
	shutdownErr  error
}

// Defaults of ADR 0032 §6 and §2.
const (
	defaultSpanQueue      = 4096
	defaultLogQueue       = 4096
	defaultMaxBatch       = 512
	defaultSpanInterval   = 5 * time.Second
	defaultLogInterval    = 2 * time.Second
	defaultExportTimeout  = 10 * time.Second
	defaultMetricInterval = 60 * time.Second
	// A metric collection and its export may take three request timeouts (30 s).
	metricTimeoutFactor = 3
)

func withDefaults(o OTelOptions) OTelOptions {
	def := func(v *int, d int) {
		if *v <= 0 {
			*v = d
		}
	}
	defD := func(v *time.Duration, d time.Duration) {
		if *v <= 0 {
			*v = d
		}
	}
	def(&o.SpanQueue, defaultSpanQueue)
	def(&o.LogQueue, defaultLogQueue)
	def(&o.MaxBatch, defaultMaxBatch)
	defD(&o.SpanInterval, defaultSpanInterval)
	defD(&o.LogInterval, defaultLogInterval)
	defD(&o.ExportTimeout, defaultExportTimeout)
	defD(&o.MetricInterval, defaultMetricInterval)
	return o
}

// NewOTel builds the OTLP pipeline described by o. It returns (nil, nil) when o.Enabled
// is false: nothing is built and the nil *OTel is the disabled state. Nothing is sent
// before the first batch or metric interval; the endpoint is not contacted here.
func NewOTel(ctx context.Context, o OTelOptions) (*OTel, error) {
	if !o.Enabled { // guard:M30
		return nil, nil //nolint:nilnil // a nil *OTel is the documented disabled state
	}
	o = withDefaults(o)
	res, err := buildResource(ctx, o.Resource)
	if err != nil {
		return nil, err
	}
	sampler, err := newSampler(o.Sampler)
	if err != nil {
		return nil, err
	}
	client := o.HTTPClient
	if client == nil {
		client = newExportClient()
	}
	ot := &OTel{res: res, signals: map[string]*signalState{}, secrets: headerSecrets(o.Headers)}

	var spanExp sdktrace.SpanExporter
	var logExp sdklog.Exporter
	var metricExp sdkmetric.Exporter
	if o.Traces {
		if spanExp = o.SpanExporter; spanExp == nil {
			if spanExp, err = newSpanExporter(ctx, o, client); err != nil {
				return nil, ot.scrubErr(err)
			}
		}
	}
	if o.Logs {
		if logExp = o.LogExporter; logExp == nil {
			if logExp, err = newLogExporter(ctx, o, client); err != nil {
				return nil, ot.scrubErr(err)
			}
		}
	}
	if o.Metrics {
		if metricExp = o.MetricExporter; metricExp == nil {
			if metricExp, err = newMetricExporter(ctx, o, client); err != nil {
				return nil, ot.scrubErr(err)
			}
		}
	}

	if spanExp != nil {
		st := &signalState{signal: SignalTraces}
		ot.signals[SignalTraces] = st
		b := newBatcher(ot, st, batcherConfig{queue: o.SpanQueue, maxBatch: o.MaxBatch, interval: o.SpanInterval, timeout: o.ExportTimeout},
			spanExp.ExportSpans)
		ot.tp = sdktrace.NewTracerProvider(
			sdktrace.WithResource(res),
			sdktrace.WithSampler(sampler),
			sdktrace.WithRawSpanLimits(defaultSpanLimits()),
			sdktrace.WithSpanProcessor(&spanProcessor{b: b, exp: spanExp}),
		)
	}
	if metricExp != nil {
		st := &signalState{signal: SignalMetrics}
		ot.signals[SignalMetrics] = st
		ot.reader = sdkmetric.NewPeriodicReader(&countingMetricExporter{Exporter: metricExp, o: ot, st: st},
			sdkmetric.WithInterval(o.MetricInterval),
			sdkmetric.WithTimeout(metricTimeoutFactor*o.ExportTimeout))
	}
	if logExp != nil {
		st := &signalState{signal: SignalLogs}
		ot.signals[SignalLogs] = st
		b := newBatcher(ot, st, batcherConfig{queue: o.LogQueue, maxBatch: o.MaxBatch, interval: o.LogInterval, timeout: o.ExportTimeout},
			logExp.Export)
		ot.lp = sdklog.NewLoggerProvider(
			sdklog.WithResource(res),
			sdklog.WithAttributeCountLimit(sdkAttributeCountLimit),
			sdklog.WithAttributeValueLengthLimit(-1),
			sdklog.WithProcessor(&logProcessor{b: b, exp: logExp}),
		)
	}
	return ot, nil
}

// sdkAttributeCountLimit is the SDK's default attribute count limit, given explicitly
// so that OTEL_SPAN_* and OTEL_LOGRECORD_* variables change nothing.
const sdkAttributeCountLimit = 128

func defaultSpanLimits() sdktrace.SpanLimits {
	return sdktrace.SpanLimits{
		AttributeValueLengthLimit:   -1,
		AttributeCountLimit:         sdkAttributeCountLimit,
		EventCountLimit:             sdkAttributeCountLimit,
		LinkCountLimit:              sdkAttributeCountLimit,
		AttributePerEventCountLimit: sdkAttributeCountLimit,
		AttributePerLinkCountLimit:  sdkAttributeCountLimit,
	}
}

// scrubErr returns err with header values removed from its text.
func (o *OTel) scrubErr(err error) error {
	return errors.New(o.scrub(err.Error()))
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

// Stats returns the cumulative export counters of the enabled signals (traces, metrics,
// logs, in that order); nil when o is nil.
func (o *OTel) Stats() []SignalStats {
	if o == nil {
		return nil
	}
	var out []SignalStats
	for _, sig := range []string{SignalTraces, SignalMetrics, SignalLogs} {
		if s := o.signals[sig]; s != nil {
			out = append(out, s.stats())
		}
	}
	return out
}

// readerDone reports the errors of a metric reader that is not attached to a meter
// provider (tests that bring their own Metrics) or was already shut down by its provider.
func readerDone(err error) bool {
	return errors.Is(err, sdkmetric.ErrReaderNotRegistered) || errors.Is(err, sdkmetric.ErrReaderShutdown)
}

// ForceFlush exports what is buffered in every signal.
func (o *OTel) ForceFlush(ctx context.Context) error {
	if o == nil {
		return nil
	}
	var errs []error
	if o.tp != nil {
		errs = append(errs, o.tp.ForceFlush(ctx))
	}
	if o.reader != nil {
		if err := o.reader.(*sdkmetric.PeriodicReader).ForceFlush(ctx); !readerDone(err) {
			errs = append(errs, err)
		}
	}
	if o.lp != nil {
		errs = append(errs, o.lp.ForceFlush(ctx))
	}
	return errors.Join(errs...)
}

// Shutdown stops traces, metrics (after a final collection) and logs, in that order,
// within ctx's deadline; what cannot be sent by then is dropped and counted. It is
// idempotent and safe on a nil *OTel.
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
			if err := o.reader.Shutdown(ctx); !readerDone(err) {
				errs = append(errs, err)
			}
		}
		if o.lp != nil {
			errs = append(errs, o.lp.Shutdown(ctx))
		}
		if err := errors.Join(errs...); err != nil {
			o.shutdownErr = o.scrubErr(err)
		}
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
