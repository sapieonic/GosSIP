package telemetry

import (
	"os"
	"regexp"
	"slices"
	"testing"

	"github.com/prometheus/otlptranslator"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// The Mimir name of every metric equals its Prometheus name (design §5), so dashboards,
// alert rules and runbooks use one name for both paths.
func TestOTLPNamesEqualPrometheusNames(t *testing.T) {
	for _, d := range Definitions() {
		if got := OTLPName(d); got != d.Name {
			t.Errorf("%s (%s, unit %q): Mimir names it %s", d.Name, d.Kind, d.Unit, got)
		}
		for _, l := range d.Labels {
			if got := OTLPLabel(l); got != l {
				t.Errorf("%s: label %s becomes %s in Mimir", d.Name, l, got)
			}
		}
	}
}

// The rules OTLPName relies on, checked against otlptranslator itself, so an upgrade that
// changes them fails here before names in Grafana Cloud change.
func TestOTLPNameRules(t *testing.T) {
	for _, c := range []struct {
		d    Def
		want string
	}{
		{Def{Name: "sip_invites_total", Kind: Counter, Unit: "{invite}"}, "sip_invites_total"}, // _total once
		{Def{Name: "sip_invites", Kind: Counter, Unit: "{invite}"}, "sip_invites_total"},       // added
		{Def{Name: "gossip_otel_dropped_total", Kind: ObservedCounter, Unit: "{item}"}, "gossip_otel_dropped_total"},
		{Def{Name: "sip_drain_state", Kind: Gauge, Unit: "1"}, "sip_drain_state_ratio"},               // why {state}
		{Def{Name: "sip_drain_state", Kind: Gauge, Unit: "{state}"}, "sip_drain_state"},               // braces: nothing
		{Def{Name: "sip_call_rtp_loss_ratio", Kind: Histogram, Unit: "1"}, "sip_call_rtp_loss_ratio"}, // histogram: no _ratio
		{Def{Name: "sip_answer_delay", Kind: Histogram, Unit: "s"}, "sip_answer_delay_seconds"},
		{Def{Name: "sip_answer_delay_seconds", Kind: Histogram, Unit: "s"}, "sip_answer_delay_seconds"},
		{Def{Name: "sip_recording_size", Kind: Histogram, Unit: "By"}, "sip_recording_size_bytes"},
		{Def{Name: "sip_recording_spool_bytes", Kind: Gauge, Unit: "By"}, "sip_recording_spool_bytes"},
		{Def{Name: "sip_calls_active", Kind: UpDown, Unit: "{call}"}, "sip_calls_active"},
		{Def{Name: "sip_probe_seconds_total", Kind: Counter, Unit: "s"}, "sip_probe_seconds_total"},
		{Def{Name: "sip.calls.active", Kind: UpDown, Unit: "{call}"}, "sip_calls_active"}, // escaping
	} {
		if got := OTLPName(c.d); got != c.want {
			t.Errorf("OTLPName(%s, %s, %q) = %s, want %s", c.d.Name, c.d.Kind, c.d.Unit, got, c.want)
		}
		// The same result straight from the library with Mimir's default strategy.
		n := otlptranslator.NewMetricNamer("", otlptranslator.UnderscoreEscapingWithSuffixes)
		if got, _ := n.Build(otlptranslator.Metric{Name: c.d.Name, Unit: c.d.Unit, Type: otlpType(c.d.Kind)}); got != c.want {
			t.Errorf("otlptranslator(%s) = %s, want %s", c.d.Name, got, c.want)
		}
	}
}

func TestOTLPSeries(t *testing.T) {
	s := OTLPSeries()
	for name, want := range map[string][]string{
		"sip_invites_total":                 {"consumer", "direction", "trunk", "result"},
		"sip_answer_delay_seconds_bucket":   {"consumer", "direction", "trunk", "le"},
		"sip_answer_delay_seconds_count":    {"consumer", "direction", "trunk"},
		"gossip_otel_export_failures_total": {"consumer", "component", "reason"},
		"gossip_process_open_fds":           {"consumer"},
		"sip_recording_size_bytes_sum":      {"consumer"},
	} {
		if got, ok := s[name]; !ok || !slices.Equal(got, want) {
			t.Errorf("%s: %v (found %v), want %v", name, got, ok, want)
		}
	}
	if _, ok := s["sip_answer_delay_seconds"]; ok {
		t.Error("a classic histogram has no series under its family name")
	}
	if _, ok := s["process_open_fds"]; ok {
		t.Error("the Prometheus process collector does not reach OTLP")
	}
}

// docOTLPNames reads the Name and OTLP name columns of the metric table of
// docs/metrics.md.
func docOTLPNames(t *testing.T) map[string]string {
	t.Helper()
	b, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	row := regexp.MustCompile("(?m)^\\| `([^`]+)` \\| `([^`]+)` \\| (?:counter|gauge|histogram) \\|")
	out := map[string]string{}
	for _, m := range row.FindAllStringSubmatch(string(b), -1) {
		out[m[1]] = m[2]
	}
	if len(out) == 0 {
		t.Fatal("no metric rows in docs/metrics.md")
	}
	return out
}

// What the SDK actually exports, not the table: every metric collected by an OTLP-side
// reader on the real Metrics is translated from its exported name, unit and data type
// (monotonic sum, non-monotonic sum, gauge, histogram) as Mimir translates OTLP, and
// the result must be the OTLP name in docs/metrics.md and the Prometheus name.
func TestExportedMetricsTranslateToDocumentedNames(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	m := newMetrics(t, Options{Readers: []sdkmetric.Reader{reader}})
	touchAll(m)
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatal(err)
	}
	docs := docOTLPNames(t)
	namer := otlptranslator.NewMetricNamer("", otlptranslator.UnderscoreEscapingWithSuffixes)
	seen := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, mt := range sm.Metrics {
			var typ otlptranslator.MetricType
			switch d := mt.Data.(type) {
			case metricdata.Sum[int64]:
				typ = sumType(d.IsMonotonic)
			case metricdata.Sum[float64]:
				typ = sumType(d.IsMonotonic)
			case metricdata.Gauge[int64], metricdata.Gauge[float64]:
				typ = otlptranslator.MetricTypeGauge
			case metricdata.Histogram[int64], metricdata.Histogram[float64]:
				typ = otlptranslator.MetricTypeHistogram
			default:
				t.Errorf("%s: exported as %T", mt.Name, mt.Data)
				continue
			}
			got, err := namer.Build(otlptranslator.Metric{Name: mt.Name, Unit: mt.Unit, Type: typ})
			if err != nil {
				t.Errorf("%s: %v", mt.Name, err)
				continue
			}
			seen[mt.Name] = true
			doc, ok := docs[mt.Name]
			switch {
			case !ok:
				t.Errorf("%s: exported but not in docs/metrics.md", mt.Name)
			case got != doc:
				t.Errorf("%s (unit %q, %v): Mimir names it %s, docs/metrics.md says %s", mt.Name, mt.Unit, typ, got, doc)
			}
			if got != mt.Name {
				t.Errorf("%s: Mimir name %s differs from the Prometheus name", mt.Name, got)
			}
		}
	}
	for name := range docs {
		if !seen[name] {
			t.Errorf("%s: in docs/metrics.md but not exported over OTLP", name)
		}
	}
}

func sumType(monotonic bool) otlptranslator.MetricType {
	if monotonic {
		return otlptranslator.MetricTypeMonotonicCounter
	}
	return otlptranslator.MetricTypeNonMonotonicCounter
}
