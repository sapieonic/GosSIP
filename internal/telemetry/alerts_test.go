package telemetry

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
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

// PromQL words that are not metric names.
var promqlWords = map[string]bool{
	"and": true, "or": true, "unless": true, "bool": true, "offset": true, "by": true, "without": true,
	"on": true, "ignoring": true, "group_left": true, "group_right": true,
	"sum": true, "min": true, "max": true, "avg": true, "count": true, "stddev": true, "stdvar": true,
	"topk": true, "bottomk": true, "quantile": true, "group": true, "count_values": true,
	"rate": true, "irate": true, "increase": true, "delta": true, "changes": true, "resets": true,
	"abs": true, "absent": true, "absent_over_time": true, "clamp_min": true, "clamp_max": true,
	"count_over_time": true, "max_over_time": true, "min_over_time": true, "avg_over_time": true,
	"sum_over_time": true, "last_over_time": true, "histogram_quantile": true, "time": true,
	"vector": true, "scalar": true, "label_replace": true, "timestamp": true,
}

var (
	selectorRE = regexp.MustCompile(`([a-zA-Z_:][a-zA-Z0-9_:]*)?\s*\{([^}]*)\}`)
	matcherRE  = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)\s*(=~|!~|!=|=)\s*"`)
	groupingRE = regexp.MustCompile(`\b(by|without|on|ignoring|group_left|group_right)\s*\(([^)]*)\)`)
	stringRE   = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	rangeRE    = regexp.MustCompile(`\[[^\]]*\]`)
	identRE    = regexp.MustCompile(`(?:^|[^a-zA-Z0-9_:.])([a-zA-Z_:][a-zA-Z0-9_:]*)`)
)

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

// checkExpr returns the problems of one PromQL expression: metric names that GosSIP does
// not expose (and are not external), and label names a selector or grouping uses that the
// metrics of the expression do not have.
func checkExpr(expr string, exposed map[string][]string) []string {
	var problems []string
	used := map[string]bool{}
	var known []string // labels of the GosSIP metrics in expr
	for _, m := range selectorRE.FindAllStringSubmatch(expr, -1) {
		name := m[1]
		labels, ok := exposed[name]
		if name == "" || !ok {
			continue // reported below as an unknown name, or external
		}
		for _, k := range matcherRE.FindAllStringSubmatch(m[2], -1) {
			if !slices.Contains(labels, k[1]) && !slices.Contains(targetLabels, k[1]) {
				problems = append(problems, fmt.Sprintf("%s has no label %q", name, k[1]))
			}
		}
	}
	rest := selectorRE.ReplaceAllString(expr, "$1 ")
	rest = stringRE.ReplaceAllString(rest, " ")
	rest = rangeRE.ReplaceAllString(rest, " ")
	var grouping []string
	for _, g := range groupingRE.FindAllStringSubmatch(rest, -1) {
		for l := range strings.SplitSeq(g[2], ",") {
			if l = strings.TrimSpace(l); l != "" {
				grouping = append(grouping, l)
			}
		}
	}
	rest = groupingRE.ReplaceAllString(rest, " ")
	external := false
	for _, m := range identRE.FindAllStringSubmatch(rest, -1) {
		name := m[1]
		if promqlWords[name] || used[name] {
			continue
		}
		used[name] = true
		switch labels, ok := exposed[name]; {
		case ok:
			known = append(known, labels...)
		case externalMetric(name):
			external = true
		default:
			problems = append(problems, fmt.Sprintf("unknown metric %q", name))
		}
	}
	if !external {
		for _, l := range grouping {
			if !slices.Contains(known, l) && !slices.Contains(targetLabels, l) {
				problems = append(problems, fmt.Sprintf("grouping label %q is on none of the metrics", l))
			}
		}
	}
	if len(used) == 0 {
		problems = append(problems, "no metric")
	}
	return problems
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
			for _, p := range checkExpr(r.Expr, exposed) {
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
		got := strings.Join(checkExpr(expr, exposed), "; ")
		if (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("%s: problems %q, want %q", expr, got, want)
		}
	}
}
