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

	// Our processors, stopped directly by Shutdown: the SDK providers return early
	// without stopping them when the shutdown ctx has ended.
	spanProc *spanProcessor
	logProc  *logProcessor
	// metricTimeout bounds the final metric collection and export.
	metricTimeout time.Duration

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

	// fail stops what the earlier signals started (batchers, the metric reader) and
	// returns err scrubbed.
	fail := func(err error) (*OTel, error) {
		stopCtx, cancel := context.WithCancel(ctx)
		cancel() // nothing was sent: stop at once
		_ = ot.Shutdown(stopCtx)
		return nil, ot.scrubErr(err)
	}

	if o.Traces {
		exp := o.SpanExporter
		if exp == nil {
			if exp, err = newSpanExporter(ctx, o, client); err != nil {
				return fail(err)
			}
		}
		b := newBatcher(ot, ot.newSignal(SignalTraces),
			batcherConfig{queue: o.SpanQueue, maxBatch: o.MaxBatch, interval: o.SpanInterval, timeout: o.ExportTimeout},
			exp.ExportSpans)
		ot.spanProc = &spanProcessor{batchProc: batchProc[sdktrace.ReadOnlySpan]{b: b, exp: exp}}
		ot.tp = sdktrace.NewTracerProvider(
			sdktrace.WithResource(res),
			sdktrace.WithSampler(sampler),
			sdktrace.WithRawSpanLimits(defaultSpanLimits()),
			sdktrace.WithSpanProcessor(ot.spanProc),
		)
	}
	if o.Metrics {
		exp := o.MetricExporter
		if exp == nil {
			if exp, err = newMetricExporter(ctx, o, client); err != nil {
				return fail(err)
			}
		}
		ot.metricTimeout = metricTimeoutFactor * o.ExportTimeout
		ot.reader = sdkmetric.NewPeriodicReader(&countingMetricExporter{Exporter: exp, o: ot, st: ot.newSignal(SignalMetrics)},
			sdkmetric.WithInterval(o.MetricInterval),
			sdkmetric.WithTimeout(ot.metricTimeout))
	}
	if o.Logs {
		exp := o.LogExporter
		if exp == nil {
			if exp, err = newLogExporter(ctx, o, client); err != nil {
				return fail(err)
			}
		}
		b := newBatcher(ot, ot.newSignal(SignalLogs),
			batcherConfig{queue: o.LogQueue, maxBatch: o.MaxBatch, interval: o.LogInterval, timeout: o.ExportTimeout},
			exp.Export)
		ot.logProc = &logProcessor{batchProc: batchProc[sdklog.Record]{b: b, exp: exp}}
		ot.lp = sdklog.NewLoggerProvider(
			sdklog.WithResource(res),
			sdklog.WithAttributeCountLimit(sdkAttributeCountLimit),
			sdklog.WithAttributeValueLengthLimit(-1),
			sdklog.WithProcessor(ot.logProc),
		)
	}
	return ot, nil
}

// newSignal registers the export-health state of an enabled signal.
func (o *OTel) newSignal(name string) *signalState {
	st := &signalState{signal: name, o: o}
	o.signals[name] = st
	return st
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

// scrubErr returns err with header values removed from its text, URLs reduced to their
// scheme and host and a collector's answer shortened (redact).
func (o *OTel) scrubErr(err error) error {
	return errors.New(o.redact(err.Error()))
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

// Traces returns the SDK tracer provider, or nil (not a no-op provider) when o is nil or
// traces are off: the zero value components take for "no tracing".
func (o *OTel) Traces() trace.TracerProvider {
	if o == nil || o.tp == nil {
		return nil
	}
	return o.tp
}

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

// Shutdown stops logs, traces and metrics (after a final collection), in that order,
// within ctx's deadline; what cannot be sent by then is dropped and counted. Logs go
// first so that the "stopped" line has the best chance; metrics go last so that their
// final collection carries the drops of the others. With a deadline, each signal gets an
// equal share of what is left when its turn comes (time a signal does not use passes to
// the next), so a black-holed collector cannot let one signal use up the budget of the
// others; each export request is bounded by that share. Our batchers are stopped even
// when the share has ended: the queue is counted as shutdown drops and the export in
// flight is cancelled, so nothing outlives Shutdown. It is idempotent and safe on a nil
// *OTel.
func (o *OTel) Shutdown(ctx context.Context) error {
	if o == nil {
		return nil
	}
	o.shutdownOnce.Do(func() {
		var steps []func(context.Context) error
		if o.lp != nil {
			steps = append(steps, func(ctx context.Context) error {
				return errors.Join(o.lp.Shutdown(ctx), o.logProc.Shutdown(ctx))
			})
		}
		if o.tp != nil {
			steps = append(steps, func(ctx context.Context) error {
				return errors.Join(o.tp.Shutdown(ctx), o.spanProc.Shutdown(ctx))
			})
		}
		if o.reader != nil {
			steps = append(steps, func(ctx context.Context) error {
				ctx, cancel := context.WithTimeout(ctx, o.metricTimeout)
				defer cancel()
				if err := o.reader.Shutdown(ctx); !readerDone(err) {
					return err
				}
				return nil
			})
		}
		errs := make([]error, 0, len(steps))
		for i, step := range steps {
			sctx, cancel := shareOf(ctx, len(steps)-i)
			errs = append(errs, step(sctx))
			cancel()
		}
		if err := errors.Join(errs...); err != nil {
			o.shutdownErr = o.scrubErr(err)
		}
	})
	return o.shutdownErr
}

// shareOf returns ctx bounded to 1/n of the time left before its deadline (unbounded
// when ctx has none).
func shareOf(ctx context.Context, n int) (context.Context, context.CancelFunc) {
	dl, ok := ctx.Deadline()
	if !ok || n <= 1 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, time.Until(dl)/time.Duration(n))
}

// InstallErrorHandler routes otel.Handle errors to o's failure counting and warnings.
// Process-wide: only cmd/gossip calls it. A nil o leaves the handler unchanged.
func InstallErrorHandler(o *OTel) {
	if o == nil {
		return
	}
	otel.SetErrorHandler(otel.ErrorHandlerFunc(o.handleError))
}
