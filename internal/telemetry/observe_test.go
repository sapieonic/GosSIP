package telemetry

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/trace"
)

// The bounded label set (design §3.5): every table label is in it, and it is exactly the
// list the design allows. Adding a key here needs a design change first.
func TestLabelAllowlist(t *testing.T) {
	want := []string{"consumer", "direction", "result", "code", "trunk", "reason", "transport", "event",
		"route", "method", "outcome", "limit", "status", "state", "version", "go_version", "component"}
	if !slices.Equal(allowedLabels, want) {
		t.Errorf("allowed labels %v, want %v", allowedLabels, want)
	}
	for _, d := range Definitions() {
		if err := checkLabels(d); err != nil {
			t.Error(err)
		}
	}
	for _, l := range []string{"call_id", "sip_call_id", "request_id", "trace_id", "to", "from", "did",
		"number", "ip", "addr", "url", "event_id"} {
		if allowedLabel(l) {
			t.Errorf("%s is allowed", l)
		}
	}
}

// The meter refuses to build a metric with a key outside the set (mutation guard M33).
func TestForbiddenLabelRefused(t *testing.T) {
	for _, l := range []string{"call_id", "number", "ip"} {
		defs := table
		d := defs[mCallsEnded]
		d.Labels = append(slices.Clone(d.Labels), l)
		defs[mCallsEnded] = d
		m, err := newWithTable(&defs)
		if err == nil {
			_ = m.Shutdown(t.Context())
			t.Fatalf("a %s label was accepted", l)
		}
		if !strings.Contains(err.Error(), l) || !strings.Contains(err.Error(), "sip_calls_ended_total") {
			t.Errorf("error %q does not name the metric and label", err)
		}
	}
	defs := table
	m, err := newWithTable(&defs)
	if err != nil {
		t.Fatalf("the real table: %v", err)
	}
	_ = m.Shutdown(t.Context())
}

func TestExportHealth(t *testing.T) {
	m := newMetrics(t, Options{})
	if _, ok := scrape(t, m)["gossip_otel_exported_total"]; ok {
		t.Fatal("export health exposed with no stats source")
	}
	m.ObserveExport(nil) // ignored
	calls := 0
	stats := func() []SignalStats { calls++; return fakeExportStats() }
	m.ObserveExport(stats)
	m.ObserveExport(func() []SignalStats { t.Error("a second source was registered"); return nil })
	fams := scrape(t, m)
	if calls != 1 {
		t.Errorf("stats read %d times in one collection", calls)
	}
	for _, c := range []struct {
		name   string
		labels map[string]string
		want   float64
	}{
		{"gossip_otel_exported_total", map[string]string{"consumer": "none", "component": "traces"}, 42},
		{"gossip_otel_exported_total", map[string]string{"component": "metrics"}, 42},
		{"gossip_otel_dropped_total", map[string]string{"component": "logs", "reason": DropShutdown}, 2},
		{"gossip_otel_export_failures_total", map[string]string{"component": "traces", "reason": FailureOther}, 3},
		{"gossip_otel_queue_items", map[string]string{"component": "logs"}, 3},
	} {
		if v, ok := sample(t, fams, c.name, c.labels); !ok || v != c.want {
			t.Errorf("%s%v = %v (found %v), want %v", c.name, c.labels, v, ok, c.want)
		}
	}
	if f := fams["gossip_otel_exported_total"]; f.GetType().String() != "COUNTER" {
		t.Errorf("exported is a %v", f.GetType())
	}
	if _, ok := sample(t, fams, "gossip_otel_queue_items", map[string]string{"component": "metrics"}); ok {
		t.Error("metrics have no queue, yet a queue series is exposed")
	}
	if n := len(fams["gossip_otel_dropped_total"].GetMetric()); n != 9 {
		t.Errorf("%d dropped series, want 3 signals × 3 reasons", n)
	}
}

func TestProcessGauges(t *testing.T) {
	var nilM *Metrics
	nilM.ObserveProcess()
	m := newMetrics(t, Options{})
	m.ObserveProcess()
	m.ObserveProcess() // registers once
	fams := scrape(t, m)
	none := map[string]string{"consumer": "none"}
	for _, name := range []string{"gossip_process_start_time_seconds", "gossip_process_open_fds",
		"gossip_process_max_fds", "gossip_go_goroutines", "gossip_go_memory_heap_bytes"} {
		v, ok := sample(t, fams, name, none)
		if !ok || v <= 0 {
			t.Errorf("%s = %v (found %v)", name, v, ok)
		}
		if n := len(fams[name].GetMetric()); n != 1 {
			t.Errorf("%s: %d series", name, n)
		}
	}
	if v, _ := sample(t, fams, "gossip_process_start_time_seconds", none); v < 1.7e9 {
		t.Errorf("start time %v is not a Unix time", v)
	}
}

// A histogram sample recorded with a call's sampled span carries its trace and span id as
// an exemplar on the OTLP path.
func TestHistogramExemplarFromSpan(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	m := &Metrics{provider: sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)), registry: prometheus.NewRegistry()}
	if err := m.buildTable(m.provider.Meter(ScopeName), &table); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Shutdown(context.Background()) })
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
		SpanID:     trace.SpanID{1, 2, 3, 4, 5, 6, 7, 8},
		TraceFlags: trace.FlagsSampled,
	})
	ctx := trace.ContextWithSpanContext(context.Background(), sc)
	m.AnswerDelay(ctx, "acme", DirectionOutbound, "t1", 3*time.Second)
	m.AnswerDelay(context.Background(), "acme", DirectionInbound, "t1", 3*time.Second)
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, sm := range rm.ScopeMetrics {
		for _, md := range sm.Metrics {
			if md.Name != "sip_answer_delay_seconds" {
				continue
			}
			for _, dp := range md.Data.(metricdata.Histogram[float64]).DataPoints {
				dir, _ := dp.Attributes.Value("direction")
				switch dir.AsString() {
				case DirectionOutbound:
					if len(dp.Exemplars) != 1 || trace.TraceID(dp.Exemplars[0].TraceID) != sc.TraceID() ||
						trace.SpanID(dp.Exemplars[0].SpanID) != sc.SpanID() {
						t.Errorf("exemplars %+v, want the span's ids", dp.Exemplars)
					}
					found = true
				default:
					if len(dp.Exemplars) != 0 {
						t.Errorf("a sample without a span has exemplars %+v", dp.Exemplars)
					}
				}
			}
		}
	}
	if !found {
		t.Fatal("no sip_answer_delay_seconds point")
	}
}

// newWithTable builds a Metrics from defs instead of the package table, on a
// manual reader, for tests of the build checks (TestForbiddenLabelRefused).
func newWithTable(defs *[numMetrics]Def) (*Metrics, error) {
	m := &Metrics{
		provider: sdkmetric.NewMeterProvider(sdkmetric.WithReader(sdkmetric.NewManualReader())),
		registry: prometheus.NewRegistry(),
	}
	if err := m.buildTable(m.provider.Meter(ScopeName), defs); err != nil {
		_ = m.provider.Shutdown(context.Background())
		return nil, err
	}
	return m, nil
}
