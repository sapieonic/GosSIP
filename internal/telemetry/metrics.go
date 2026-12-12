package telemetry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/otlptranslator"
	"go.opentelemetry.io/otel/attribute"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
)

// meterName is the instrumentation scope of every GosSIP instrument (an alias of ScopeName).
const meterName = ScopeName

// Metrics holds the instruments built from the metric table and the
// Prometheus registry they are exported through. Its recording methods are
// safe for concurrent use and are no-ops on a nil *Metrics, so packages can
// take an optional *Metrics without nil checks.
type Metrics struct {
	provider *sdkmetric.MeterProvider
	registry *prometheus.Registry

	counters   [numMetrics]metric.Int64Counter
	updowns    [numMetrics]metric.Int64UpDownCounter
	histograms [numMetrics]metric.Float64Histogram
	gauges     [numMetrics]*gaugeState
	reg        metric.Registration

	hooksMu sync.Mutex
	hooks   []func()
}

// Options configure New.
type Options struct {
	// RuntimeMetrics adds the Go runtime and process collectors (go_*,
	// process_*) to the scrape output.
	RuntimeMetrics bool
	// Readers are added to the meter provider next to the Prometheus exporter: the OTLP
	// periodic reader when OTLP metrics are on (ADR 0032 §5). The Prometheus page does not
	// change.
	Readers []sdkmetric.Reader
	// Resource describes the process to the readers; nil is the SDK default. The
	// Prometheus page does not show it (no target_info).
	Resource *resource.Resource
}

// New builds every instrument in the table on an OpenTelemetry meter whose
// reader is a Prometheus exporter with its own registry. Exposed names are
// exactly the table names: no unit or type suffixes, no scope labels, no
// target_info.
func New(opts Options) (*Metrics, error) {
	reg := prometheus.NewRegistry()
	if opts.RuntimeMetrics {
		reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	}
	exp, err := otelprom.New(
		otelprom.WithRegisterer(reg),
		otelprom.WithoutScopeInfo(),
		otelprom.WithoutTargetInfo(),
		otelprom.WithTranslationStrategy(otlptranslator.UnderscoreEscapingWithoutSuffixes),
	)
	if err != nil {
		return nil, fmt.Errorf("telemetry: prometheus exporter: %w", err)
	}
	mpOpts := []sdkmetric.Option{sdkmetric.WithReader(exp)}
	for _, r := range opts.Readers {
		if r != nil {
			mpOpts = append(mpOpts, sdkmetric.WithReader(r))
		}
	}
	if opts.Resource != nil {
		mpOpts = append(mpOpts, sdkmetric.WithResource(opts.Resource))
	}
	m := &Metrics{
		provider: sdkmetric.NewMeterProvider(mpOpts...),
		registry: reg,
	}
	if err := m.build(m.provider.Meter(meterName)); err != nil {
		_ = m.provider.Shutdown(context.Background())
		return nil, err
	}
	m.Draining(false)
	return m, nil
}

func (m *Metrics) build(meter metric.Meter) error {
	var observables []metric.Observable
	gaugeInsts := map[id]metric.Float64ObservableGauge{}
	for i := range numMetrics {
		d := table[i]
		var err error
		switch d.Kind {
		case Counter:
			m.counters[i], err = meter.Int64Counter(d.Name, metric.WithUnit(d.Unit), metric.WithDescription(d.Help))
		case UpDown:
			m.updowns[i], err = meter.Int64UpDownCounter(d.Name, metric.WithUnit(d.Unit), metric.WithDescription(d.Help))
		case Histogram:
			m.histograms[i], err = meter.Float64Histogram(d.Name, metric.WithUnit(d.Unit), metric.WithDescription(d.Help),
				metric.WithExplicitBucketBoundaries(d.Buckets...))
		case Gauge:
			var g metric.Float64ObservableGauge
			g, err = meter.Float64ObservableGauge(d.Name, metric.WithUnit(d.Unit), metric.WithDescription(d.Help))
			if err == nil {
				m.gauges[i] = newGaugeState()
				gaugeInsts[i] = g
				observables = append(observables, g)
			}
		case ObservedCounter:
			// Built with its stats source (ObserveExport); until then no instrument.
		default:
			err = errors.New("unknown kind")
		}
		if err != nil {
			return fmt.Errorf("telemetry: instrument %s: %w", d.Name, err)
		}
	}
	reg, err := meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		m.runHooks()
		for i, g := range gaugeInsts {
			m.gauges[i].observe(func(v float64, set attribute.Set) {
				o.ObserveFloat64(g, v, metric.WithAttributeSet(set))
			})
		}
		return nil
	}, observables...)
	if err != nil {
		return fmt.Errorf("telemetry: gauge callback: %w", err)
	}
	m.reg = reg
	return nil
}

// OnCollect adds f to the functions run at every collection (scrape) before the
// gauges are read, for gauges that mirror state owned elsewhere (SetInventory).
// f must be fast and must not record into a Counter, UpDown or Histogram.
func (m *Metrics) OnCollect(f func()) {
	if m == nil || f == nil {
		return
	}
	m.hooksMu.Lock()
	m.hooks = append(m.hooks, f)
	m.hooksMu.Unlock()
}

func (m *Metrics) runHooks() {
	m.hooksMu.Lock()
	hooks := slices.Clone(m.hooks)
	m.hooksMu.Unlock()
	for _, f := range hooks {
		f()
	}
}

// Handler serves GET /metrics (Prometheus text format) and GET /healthz
// (liveness: 200 "ok" while the process serves HTTP). Mount it on the ops
// address. It is safe on a nil *Metrics (then /metrics is 404).
func (m *Metrics) Handler() http.Handler {
	mux := http.NewServeMux()
	if m != nil {
		mux.Handle("GET /metrics", promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{}))
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok\n"))
	})
	return mux
}

// Shutdown stops the meter provider. Recording after Shutdown is a no-op.
func (m *Metrics) Shutdown(ctx context.Context) error {
	if m == nil {
		return nil
	}
	if m.reg != nil {
		_ = m.reg.Unregister()
	}
	return m.provider.Shutdown(ctx)
}

// attrs zips the table's label keys with values. A missing or empty consumer
// becomes ConsumerUnknown and other missing values become "unknown", so a
// wrong call never produces a series with different labels.
func attrs(i id, values []string) attribute.Set {
	keys := table[i].Labels
	kv := make([]attribute.KeyValue, len(keys))
	for n, k := range keys {
		v := ""
		if n < len(values) {
			v = values[n]
		}
		if v == "" {
			v = ConsumerUnknown
		}
		kv[n] = attribute.String(k, v)
	}
	return attribute.NewSet(kv...)
}

func (m *Metrics) add(i id, n int64, values ...string) {
	if m == nil || n <= 0 {
		return
	}
	m.counters[i].Add(context.Background(), n, metric.WithAttributeSet(attrs(i, values)))
}

func (m *Metrics) addUpDown(i id, n int64, values ...string) {
	if m == nil || n == 0 {
		return
	}
	m.updowns[i].Add(context.Background(), n, metric.WithAttributeSet(attrs(i, values)))
}

func (m *Metrics) observe(i id, v float64, values ...string) {
	if m == nil || v < 0 {
		return
	}
	m.histograms[i].Record(context.Background(), v, metric.WithAttributeSet(attrs(i, values)))
}

func (m *Metrics) set(i id, v float64, values ...string) {
	if m == nil {
		return
	}
	m.gauges[i].set(attrs(i, values), v)
}

func (m *Metrics) forget(i id, values ...string) {
	if m == nil {
		return
	}
	m.gauges[i].remove(attrs(i, values))
}

// gaugeState holds the current value of each series of a Gauge metric; the
// observable callback reports it at collection time.
type gaugeState struct {
	mu     sync.Mutex
	series map[attribute.Distinct]gaugeSeries
}

type gaugeSeries struct {
	set attribute.Set
	v   float64
}

func newGaugeState() *gaugeState {
	return &gaugeState{series: map[attribute.Distinct]gaugeSeries{}}
}

func (g *gaugeState) set(s attribute.Set, v float64) {
	g.mu.Lock()
	g.series[s.Equivalent()] = gaugeSeries{set: s, v: v}
	g.mu.Unlock()
}

// replace swaps every series for the given ones.
func (g *gaugeState) replace(series []gaugeSeries) {
	next := make(map[attribute.Distinct]gaugeSeries, len(series))
	for _, s := range series {
		next[s.set.Equivalent()] = s
	}
	g.mu.Lock()
	g.series = next
	g.mu.Unlock()
}

func (g *gaugeState) remove(s attribute.Set) {
	g.mu.Lock()
	delete(g.series, s.Equivalent())
	g.mu.Unlock()
}

func (g *gaugeState) observe(fn func(v float64, s attribute.Set)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, s := range g.series {
		fn(s.v, s.set)
	}
}

// Gatherer returns the Prometheus registry behind Handler, for tests and for
// pushing to another exposition path. A nil *Metrics gathers nothing.
func (m *Metrics) Gatherer() prometheus.Gatherer {
	if m == nil {
		return prometheus.Gatherers{}
	}
	return m.registry
}
