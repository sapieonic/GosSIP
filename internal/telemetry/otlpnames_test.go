package telemetry

import (
	"slices"
	"testing"

	"github.com/prometheus/otlptranslator"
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
