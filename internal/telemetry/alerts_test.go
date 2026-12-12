package telemetry

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/common/model"
	"go.yaml.in/yaml/v4"
)

// alertRulesPath is the Prometheus rules file shipped for operators.
var alertRulesPath = filepath.Join("..", "..", "deploy", "prometheus", "gossip-alerts.yml")

// operationsPath documents each alert (§6).
var operationsPath = filepath.Join("..", "..", "docs", "operations.md")

type ruleFile struct {
	Groups []struct {
		Name  string `yaml:"name"`
		Rules []struct {
			Alert       string            `yaml:"alert"`
			Expr        string            `yaml:"expr"`
			For         string            `yaml:"for"`
			Labels      map[string]string `yaml:"labels"`
			Annotations map[string]string `yaml:"annotations"`
		} `yaml:"rules"`
	} `yaml:"groups"`
}

// externalMetric reports whether name comes from another exporter the rules may use:
// node_exporter on the host, and Prometheus' own up.
func externalMetric(name string) bool {
	return name == "up" || strings.HasPrefix(name, "node_")
}

// Labels every scraped series has (added by Prometheus) or that histograms add.
var targetLabels = []string{"job", "instance"}

// exposedLabels maps every metric family a GosSIP process exposes (with the runtime
// collectors the app enables) to its label names; histogram series names are included.
func exposedLabels(t *testing.T) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, d := range Definitions() {
		out[d.Name] = d.Labels
		if d.Kind == Histogram {
			out[d.Name+"_bucket"] = append(slices.Clone(d.Labels), "le")
			out[d.Name+"_sum"] = d.Labels
			out[d.Name+"_count"] = d.Labels
		}
	}
	m := newMetrics(t, Options{RuntimeMetrics: true})
	fams, err := m.Gatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fams {
		if _, ok := out[f.GetName()]; ok {
			continue
		}
		var labels []string
		if len(f.GetMetric()) > 0 {
			for _, l := range f.GetMetric()[0].GetLabel() {
				labels = append(labels, l.GetName())
			}
		}
		out[f.GetName()] = labels
	}
	return out
}

// docRow returns the table row of docs/operations.md that documents alert.
func docRow(doc, alert string) string {
	for line := range strings.SplitSeq(doc, "\n") {
		if strings.HasPrefix(line, "| `"+alert+"` |") {
			return line
		}
	}
	return ""
}

// TestAlertRulesUseRealMetrics keeps deploy/prometheus/gossip-alerts.yml in step with the
// code: every metric an alert reads must be one GosSIP exposes (or a known external one),
// with the labels it uses; every alert has a severity, a summary and a valid for; and each
// alert is documented in docs/operations.md §6.
func TestAlertRulesUseRealMetrics(t *testing.T) {
	raw, err := os.ReadFile(alertRulesPath)
	if err != nil {
		t.Fatal(err)
	}
	var rf ruleFile
	if err := yaml.Unmarshal(raw, &rf); err != nil {
		t.Fatalf("%s: %v", alertRulesPath, err)
	}
	ops, err := os.ReadFile(operationsPath)
	if err != nil {
		t.Fatal(err)
	}
	exposed := exposedLabels(t)
	seen := map[string]bool{}
	n := 0
	for _, g := range rf.Groups {
		if len(g.Rules) == 0 {
			t.Errorf("group %s has no rules", g.Name)
		}
		for _, r := range g.Rules {
			n++
			if r.Alert == "" || seen[r.Alert] {
				t.Errorf("group %s: missing or duplicate alert name %q", g.Name, r.Alert)
			}
			seen[r.Alert] = true
			for _, p := range CheckExpr(r.Expr, exposed, externalMetric, targetLabels) {
				t.Errorf("%s: %s\n  expr: %s", r.Alert, p, r.Expr)
			}
			if _, err := model.ParseDuration(r.For); err != nil {
				t.Errorf("%s: for %q: %v", r.Alert, r.For, err)
			}
			if !slices.Contains([]string{"page", "warn", "info"}, r.Labels["severity"]) {
				t.Errorf("%s: severity %q", r.Alert, r.Labels["severity"])
			}
			if r.Annotations["summary"] == "" {
				t.Errorf("%s: no summary", r.Alert)
			}
			if row := docRow(string(ops), r.Alert); row == "" {
				t.Errorf("%s is not documented in %s §6", r.Alert, operationsPath)
			} else if want := "`" + strings.ReplaceAll(strings.Join(strings.Fields(r.Expr), " "), "|", `\|`) + "`"; !strings.Contains(row, want) {
				t.Errorf("%s: the PromQL in %s §6 differs from the rules file; want %s", r.Alert, operationsPath, want)
			}
		}
	}
	if n < 20 {
		t.Fatalf("only %d alerts parsed from %s", n, alertRulesPath)
	}
}

// The checker itself must catch drift: a renamed metric, a label that does not exist, and
// a grouping by a label no metric has.
func TestCheckExprCatchesDrift(t *testing.T) {
	exposed := exposedLabels(t)
	for expr, want := range map[string]string{
		`rate(sip_invites_total{result="x"}[5m]) > 0`:                                           "",
		`sum by (consumer, trunk) (rate(sip_rtp_packets_lost_total[5m]))`:                       "",
		`histogram_quantile(0.9, sum by (le) (rate(sip_rtp_jitter_seconds_bucket[5m]))) > 0.06`: "",
		`sip_trunks offset 1h < 2 and abs(node_timex_offset_seconds) > 1`:                       "",
		`changes(process_start_time_seconds{job="gossip"}[30m]) > 0`:                            "",
		`rate(sip_invite_total[5m]) > 0`:                                                        `unknown metric "sip_invite_total"`,
		`rate(sip_calls_ended_total{trunk="a"}[5m]) > 0`:                                        `has no label "trunk"`,
		`sum by (route) (rate(sip_invites_total[5m]))`:                                          `grouping label "route"`,
		`up == 0 or rate(gossip_no_such_metric_total[5m]) > 0`:                                  "unknown metric",
	} {
		got := strings.Join(CheckExpr(expr, exposed, externalMetric, targetLabels), "; ")
		if (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("%s: problems %q, want %q", expr, got, want)
		}
	}
}

// promOnly are the Prometheus-side series the rules file may read that never reach Mimir
// over OTLP: the scrape's up and the client library's process collector. Grafana rules use
// other means for them (design §6.1: not reporting, boot ids, gossip_process_*).
func promOnly(name string) bool {
	return externalMetric(name) || strings.HasPrefix(name, "process_") || strings.HasPrefix(name, "go_")
}

// TestAlertRulesUseOTLPNames runs every rule of the Prometheus file against the names and
// labels Mimir has for GosSIP over OTLP (OTLPSeries plus the labels Mimir adds), so that a
// rule ported to Grafana Cloud name for name finds its series. Prometheus-side series
// (promOnly) count as external: their Grafana counterparts are not name for name.
func TestAlertRulesUseOTLPNames(t *testing.T) {
	raw, err := os.ReadFile(alertRulesPath)
	if err != nil {
		t.Fatal(err)
	}
	var rf ruleFile
	if err := yaml.Unmarshal(raw, &rf); err != nil {
		t.Fatal(err)
	}
	otlp := OTLPSeries()
	n := 0
	for _, g := range rf.Groups {
		for _, r := range g.Rules {
			// job and instance exist in Mimir too (MimirLabels), so the selectors keep working.
			n++
			for _, p := range CheckExpr(r.Expr, otlp, promOnly, MimirLabels) {
				t.Errorf("%s over OTLP: %s\n  expr: %s", r.Alert, p, r.Expr)
			}
		}
	}
	if n < 20 {
		t.Fatalf("only %d rules checked against OTLP names", n)
	}
	// The checker sees the OTLP side: a histogram family name and a Prometheus-only label
	// are refused, service_name is accepted.
	for expr, want := range map[string]string{
		`sum by (service_name) (rate(sip_invites_total{service_name=~"gossip(-.+)?"}[5m])) > 0`: "",
		`sip_answer_delay_seconds > 1`:                                           "unknown metric",
		`sum by (le) (rate(sip_answer_delay_seconds_bucket{direction="x"}[5m]))`: "",
		`gossip_process_open_fds / gossip_process_max_fds > 0.8`:                 "",
		`rate(gossip_otel_dropped_total{signal="traces"}[5m]) > 0`:               `has no label "signal"`,
	} {
		got := strings.Join(CheckExpr(expr, otlp, nil, MimirLabels), "; ")
		if (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("%s: problems %q, want %q", expr, got, want)
		}
	}
}
