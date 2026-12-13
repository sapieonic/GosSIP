// Package grafana_test checks GosSIP's Grafana Cloud alert rules and dashboard (grafana/) against
// the metric table of internal/telemetry, under the names the metrics have in Mimir after OTLP
// ingestion, and keeps the rules in step with deploy/prometheus/gossip-alerts.yml
// (docs/telemetry-design.md §6). The directory holds only tests: Terraform applies the module.
package grafana_test

import (
	"encoding/json"
	"flag"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/prometheus/common/model"
	"go.yaml.in/yaml/v4"

	"github.com/sapieonic/gossip/internal/telemetry"
)

var renderOut = flag.String("out", "", "TestRenderPromtool writes the rendered Prometheus rule file here")

const (
	rulesPath      = "rules/gossip-rules.yaml"
	dashboardPath  = "dashboards/gossip-overview.json"
	variablesPath  = "terraform/variables.tf"
	alertingPath   = "terraform/alerting.tf"
	dashboardTF    = "terraform/dashboard.tf"
	promRulesPath  = "../deploy/prometheus/gossip-alerts.yml"
	operationsPath = "../docs/operations.md"
)

// The consumer's deployment template (magick-agency grafana/terraform/alerting.tf): one
// notification policy routes both services, so the text must not drift.
const deploymentTemplate = `{{ if match "-Staging$" $labels.service_name }}staging{{ else if match "-Dedicated$" $labels.service_name }}dedicated{{ else if $labels.service_name }}production{{ else }}unknown{{ end }}`

// Labels Mimir adds to every OTLP series: promoted resource attributes, job and instance.
var promotedLabels = telemetry.MimirLabels

// Rules that are new in Grafana and in the Prometheus file (design §4). MERGE NOTE: P5.2 adds
// them to deploy/prometheus/gossip-alerts.yml; until then the in-step test logs them.
var newRules = []string{"GossipTelemetryExportFailing", "GossipTelemetryDropping"}

// Prometheus alerts whose Grafana expression is a different query (design §6.1), so the
// threshold is not compared.
var rewritten = map[string]bool{"GossipDown": true, "GossipUnplannedRestart": true}

// Metric names the rewritten rules swap (Prometheus name → OTLP counterpart).
var swappedMetrics = map[string]string{
	"up":                         "gossip_build_info",
	"process_start_time_seconds": "gossip_build_info",
	"process_open_fds":           "gossip_process_open_fds",
	"process_max_fds":            "gossip_process_max_fds",
}

type rule struct {
	UID         string  `yaml:"uid"`
	Name        string  `yaml:"name"`
	Group       string  `yaml:"group"`
	Source      string  `yaml:"source"`
	Expr        string  `yaml:"expr"`
	Op          string  `yaml:"op"`
	Threshold   float64 `yaml:"threshold"`
	For         string  `yaml:"for"`
	Severity    string  `yaml:"severity"`
	NoDataState string  `yaml:"no_data_state"`
	Summary     string  `yaml:"summary"`
	Description string  `yaml:"description"`
	Runbook     string  `yaml:"runbook"`
	Host        bool    `yaml:"host"`
}

var (
	otlpSeries = telemetry.OTLPSeries
	checkExpr  = telemetry.CheckExpr
)

func loadRules(t *testing.T) []rule {
	t.Helper()
	raw, err := os.ReadFile(rulesPath)
	if err != nil {
		t.Fatal(err)
	}
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	dec.KnownFields(true)
	var doc struct {
		Rules []rule `yaml:"rules"`
	}
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("%s: %v", rulesPath, err)
	}
	if len(doc.Rules) < 30 {
		t.Fatalf("only %d rules in %s", len(doc.Rules), rulesPath)
	}
	return doc.Rules
}

type promAlert struct {
	Group       string
	Alert       string            `yaml:"alert"`
	Expr        string            `yaml:"expr"`
	For         string            `yaml:"for"`
	Labels      map[string]string `yaml:"labels"`
	Annotations map[string]string `yaml:"annotations"`
}

func loadPromAlerts(t *testing.T) []promAlert {
	t.Helper()
	raw, err := os.ReadFile(promRulesPath)
	if err != nil {
		t.Fatal(err)
	}
	var rf struct {
		Groups []struct {
			Name  string      `yaml:"name"`
			Rules []promAlert `yaml:"rules"`
		} `yaml:"groups"`
	}
	if err := yaml.Unmarshal(raw, &rf); err != nil {
		t.Fatalf("%s: %v", promRulesPath, err)
	}
	var out []promAlert
	for _, g := range rf.Groups {
		for _, a := range g.Rules {
			a.Group = g.Name
			out = append(out, a)
		}
	}
	return out
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// tfDefault returns the default of a string variable in variables.tf.
func tfDefault(t *testing.T, name string) string {
	t.Helper()
	re := regexp.MustCompile(`(?s)variable "` + regexp.QuoteMeta(name) + `" \{.*?\n\s*default\s*=\s*("(?:[^"\\]|\\.)*")`)
	m := re.FindStringSubmatch(readFile(t, variablesPath))
	if m == nil {
		t.Fatalf("%s: no string default for variable %s", variablesPath, name)
	}
	v, err := strconv.Unquote(m[1])
	if err != nil {
		t.Fatalf("%s: default of %s: %v", variablesPath, name, err)
	}
	return v
}

// substitute replaces the tokens as alerting.tf does, with the Terraform defaults.
func substitute(t *testing.T, expr string) string {
	t.Helper()
	sel := `service_name=~"` + tfDefault(t, "gossip_service_name_regex") + `"`
	return strings.ReplaceAll(strings.ReplaceAll(expr, "__SEL__", sel), "__NODE__", tfDefault(t, "node_selector"))
}

func isNode(name string) bool { return strings.HasPrefix(name, "node_") }

var (
	stringRE   = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	braceRE    = regexp.MustCompile(`\{[^}]*\}`)
	rangeRE    = regexp.MustCompile(`\[[^\]]*\]`)
	groupingRE = regexp.MustCompile(`\b(by|without|on|ignoring|group_left|group_right)\s*\(([^)]*)\)`)
	identRE    = regexp.MustCompile(`[a-zA-Z_:][a-zA-Z0-9_:]*`)
	labelRefRE = regexp.MustCompile(`\$labels\.([a-zA-Z_][a-zA-Z0-9_]*)`)
	durationRE = regexp.MustCompile(`\[([0-9]+[smhdw])\]`)
)

// metricNames returns the metric names an expression reads: identifiers outside strings,
// matchers, ranges and groupings that are neither keywords nor function calls.
func metricNames(expr string) []string {
	rest := stringRE.ReplaceAllString(expr, " ")
	rest = braceRE.ReplaceAllString(rest, " ")
	rest = rangeRE.ReplaceAllString(rest, " ")
	rest = groupingRE.ReplaceAllString(rest, " ")
	var out []string
	for _, loc := range identRE.FindAllStringIndex(rest, -1) {
		name := rest[loc[0]:loc[1]]
		if loc[0] > 0 && strings.ContainsRune("0123456789.$", rune(rest[loc[0]-1])) {
			continue // a duration or number suffix (5m, 5e9), or a variable
		}
		if strings.HasPrefix(strings.TrimLeft(rest[loc[1]:], " \t\n"), "(") {
			continue // a function or aggregation
		}
		switch name {
		case "and", "or", "unless", "offset", "bool", "by", "without", "on", "ignoring", "inf", "nan":
			continue
		}
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// groupings returns the label lists of every "by (...)" and "without (...)" clause.
func groupings(expr, keyword string) [][]string {
	var out [][]string
	for _, g := range groupingRE.FindAllStringSubmatch(stringRE.ReplaceAllString(expr, `""`), -1) {
		if g[1] != keyword {
			continue
		}
		var labels []string
		for l := range strings.SplitSeq(g[2], ",") {
			labels = append(labels, strings.TrimSpace(l))
		}
		out = append(out, labels)
	}
	return out
}

// TestRulesUseOTLPNames: every expression, with the tokens replaced, reads only metrics and
// labels GosSIP has in Mimir (plus node_exporter's, in host rules only).
func TestRulesUseOTLPNames(t *testing.T) {
	series := otlpSeries()
	for _, r := range loadRules(t) {
		external := func(name string) bool { return r.Host && isNode(name) }
		expr := substitute(t, r.Expr)
		for _, p := range checkExpr(expr, series, external, promotedLabels) {
			t.Errorf("%s: %s\n  expr: %s", r.UID, p, expr)
		}
		if r.Host {
			for _, m := range metricNames(r.Expr) {
				if !isNode(m) {
					t.Errorf("%s: host rule reads %s, not a node_exporter metric", r.UID, m)
				}
			}
		}
	}
}

// The checker must catch drift in a rule: a renamed metric, a missing label, a grouping by a
// label no metric has, and node_exporter outside host rules.
func TestCheckerCatchesDrift(t *testing.T) {
	series := otlpSeries()
	never := func(string) bool { return false }
	for expr, want := range map[string]string{
		`sum by (service_name, consumer) (rate(sip_invites_total{service_name=~"x"}[5m]))`: "",
		`rate(sip_invite_total[5m])`:                                       `unknown metric "sip_invite_total"`,
		`rate(sip_calls_ended_total{trunk="a"}[5m])`:                       `has no label "trunk"`,
		`sum by (route) (rate(sip_invites_total[5m]))`:                     `grouping label "route"`,
		`process_open_fds / process_max_fds`:                               `unknown metric "process_open_fds"`,
		`rate(node_netstat_Udp_RcvbufErrors[5m]) > 0`:                      `unknown metric "node_netstat_Udp_RcvbufErrors"`,
		`histogram_quantile(0.9, rate(sip_rtp_jitter_seconds_bucket[5m]))`: "",
	} {
		got := strings.Join(checkExpr(expr, series, never, promotedLabels), "; ")
		if (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("%s: problems %q, want %q", expr, got, want)
		}
	}
	if got := metricNames(`sum by (a) (rate(x_total{b="c"}[5m])) / on (a) y offset 1h > 5e9`); !slices.Equal(got, []string{"x_total", "y"}) {
		t.Errorf("metricNames = %v", got)
	}
}

// comparison splits a Prometheus expression of the form "body op number" (op at the top level,
// no and/or/unless at the top level); ok is false for any other shape.
func comparison(expr string) (op string, value float64, ok bool) {
	s := strings.Join(strings.Fields(stringRE.ReplaceAllString(expr, `""`)), " ")
	m := regexp.MustCompile(`^(.*?)\s*(==|!=|>=|<=|>|<)\s*(-?[0-9.]+(?:e[-+]?[0-9]+)?)$`).FindStringSubmatch(s)
	if m == nil {
		return "", 0, false
	}
	depth := 0
	body := m[1]
	for i := 0; i < len(body); i++ {
		switch body[i] {
		case '(', '{', '[':
			depth++
		case ')', '}', ']':
			depth--
		}
		if depth == 0 {
			rest := body[i:]
			for _, kw := range []string{" and ", " or ", " unless ", " > ", " < ", " == ", " != ", " >= ", " <= "} {
				if strings.HasPrefix(rest, kw) {
					return "", 0, false
				}
			}
		}
	}
	v, err := strconv.ParseFloat(m[3], 64)
	if err != nil {
		return "", 0, false
	}
	return m[2], v, true
}

// thresholdMatches reports whether a Grafana threshold is the Prometheus comparison. "== v" on
// the integer-valued gauges the rules compare (states, counts) is "lt v+1" or "gt v-1".
func thresholdMatches(promOp string, promV float64, op string, v float64) bool {
	switch promOp {
	case ">":
		return op == "gt" && v == promV
	case "<":
		return op == "lt" && v == promV
	case "==":
		return (op == "lt" && v == promV+1) || (op == "gt" && v == promV-1)
	}
	return false
}

// TestRulesInStepWithPrometheusFile: every alert of deploy/prometheus/gossip-alerts.yml has
// exactly one Grafana rule (source), with the severity mapped, the same for, the same threshold
// and the same metrics (OTLP counterparts of the process and up metrics).
func TestRulesInStepWithPrometheusFile(t *testing.T) {
	rules := loadRules(t)
	bySource := map[string][]rule{}
	for _, r := range rules {
		if r.Source == "" {
			t.Errorf("%s: no source", r.UID)
			continue
		}
		bySource[r.Source] = append(bySource[r.Source], r)
	}
	severity := map[string]string{"page": "critical", "warn": "warning", "info": "warning"}
	inProm := map[string]bool{}
	for _, a := range loadPromAlerts(t) {
		inProm[a.Alert] = true
		rs := bySource[a.Alert]
		if len(rs) != 1 {
			t.Errorf("%s: %d Grafana rules with this source, want 1", a.Alert, len(rs))
			continue
		}
		r := rs[0]
		if want := severity[a.Labels["severity"]]; r.Severity != want {
			t.Errorf("%s: severity %q, want %q (Prometheus %q)", r.UID, r.Severity, want, a.Labels["severity"])
		}
		pf, err1 := model.ParseDuration(a.For)
		gf, err2 := model.ParseDuration(r.For)
		if err1 != nil || err2 != nil || pf != gf {
			t.Errorf("%s: for %q, Prometheus %q", r.UID, r.For, a.For)
		}
		if op, v, ok := comparison(a.Expr); ok && !rewritten[a.Alert] && !thresholdMatches(op, v, r.Op, r.Threshold) {
			t.Errorf("%s: threshold %s %v, Prometheus %s %v", r.UID, r.Op, r.Threshold, op, v)
		}
		if host := slices.ContainsFunc(metricNames(a.Expr), isNode); host != r.Host {
			t.Errorf("%s: host %v, but the Prometheus rule reads node_exporter: %v", r.UID, r.Host, host)
		}
		var want []string
		for _, m := range metricNames(a.Expr) {
			if s, ok := swappedMetrics[m]; ok {
				m = s
			}
			if !slices.Contains(want, m) {
				want = append(want, m)
			}
		}
		got := slices.DeleteFunc(metricNames(r.Expr), func(m string) bool {
			return m == "gossip_build_info" && !slices.Contains(want, m) // the new-series guard
		})
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s: reads %v, the Prometheus rule %v", r.UID, got, want)
		}
	}
	for src, rs := range bySource {
		if inProm[src] {
			continue
		}
		if slices.Contains(newRules, src) {
			t.Logf("MERGE NOTE: %s (%s) is not in %s yet (P5.2 adds it)", src, rs[0].UID, promRulesPath)
			continue
		}
		t.Errorf("%s: source %s is not an alert of %s", rs[0].UID, src, promRulesPath)
	}
	for _, n := range newRules {
		if len(bySource[n]) != 1 {
			t.Errorf("new rule %s: %d Grafana rules, want 1", n, len(bySource[n]))
		}
	}
}

// slug is GitHub's heading anchor.
func slug(heading string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(heading) {
		switch {
		case r == ' ':
			b.WriteRune('-')
		case r == '-' || r == '_' || ('a' <= r && r <= 'z') || ('0' <= r && r <= '9'):
			b.WriteRune(r)
		}
	}
	return b.String()
}

// TestRulesShape: uids, names, fields, the selector on every metric, groupings that keep
// service_name and drop instance, placeholders that survive the aggregation, the new-series
// guard on every increase(), runbook anchors, and the rule labels in alerting.tf.
func TestRulesShape(t *testing.T) {
	rules := loadRules(t)
	ops := readFile(t, operationsPath)
	anchors := map[string]bool{}
	for line := range strings.SplitSeq(ops, "\n") {
		if h, ok := strings.CutPrefix(strings.TrimLeft(line, "#"), " "); ok && strings.HasPrefix(line, "#") {
			anchors[slug(h)] = true
		}
	}
	uidRE := regexp.MustCompile(`^gossip-[a-z0-9]+(-[a-z0-9]+)*$`)
	increaseRE := regexp.MustCompile(`increase\(([a-zA-Z_:][a-zA-Z0-9_:]*)(\{[^}]*\})\[([0-9]+[smhd])\]\)`)
	uids, names := map[string]bool{}, map[string]bool{}
	for _, r := range rules {
		if !uidRE.MatchString(r.UID) || len(r.UID) > 40 || uids[r.UID] {
			t.Errorf("uid %q: not gossip-kebab-case, over 40 characters or duplicate", r.UID)
		}
		uids[r.UID] = true
		if r.Name == "" || names[r.Name] {
			t.Errorf("%s: missing or duplicate name %q", r.UID, r.Name)
		}
		names[r.Name] = true
		if !regexp.MustCompile(`^[a-z]+$`).MatchString(r.Group) {
			t.Errorf("%s: group %q", r.UID, r.Group)
		}
		if r.Op != "gt" && r.Op != "lt" {
			t.Errorf("%s: op %q", r.UID, r.Op)
		}
		if math.IsNaN(r.Threshold) {
			t.Errorf("%s: threshold", r.UID)
		}
		if _, err := model.ParseDuration(r.For); err != nil {
			t.Errorf("%s: for %q: %v", r.UID, r.For, err)
		}
		if r.Severity != "critical" && r.Severity != "warning" {
			t.Errorf("%s: severity %q", r.UID, r.Severity)
		}
		if !slices.Contains([]string{"OK", "NoData", "Alerting"}, r.NoDataState) {
			t.Errorf("%s: no_data_state %q", r.UID, r.NoDataState)
		}
		if r.Summary == "" || r.Description == "" {
			t.Errorf("%s: no summary or description", r.UID)
		}
		if anchor, ok := strings.CutPrefix(r.Runbook, "docs/operations.md#"); !ok {
			t.Errorf("%s: runbook %q is not a docs/operations.md anchor", r.UID, r.Runbook)
		} else if !anchors[anchor] {
			if strings.HasPrefix(anchor, "13") {
				t.Logf("MERGE NOTE: %s: runbook anchor #%s waits for P1.2's §13", r.UID, anchor)
			} else {
				t.Errorf("%s: docs/operations.md has no heading #%s", r.UID, anchor)
			}
		}

		// The selector on every metric.
		for _, m := range metricNames(r.Expr) {
			re := regexp.MustCompile(`(?:^|[^a-zA-Z0-9_:])` + regexp.QuoteMeta(m) + `(\{[^}]*\})?(?:[^a-zA-Z0-9_:]|$)`)
			token := "__SEL__"
			if isNode(m) {
				token = "__NODE__"
			}
			for _, occ := range re.FindAllStringSubmatch(r.Expr, -1) {
				if !strings.Contains(occ[1], token) {
					t.Errorf("%s: %s%s has no %s", r.UID, m, occ[1], token)
				}
			}
		}
		if strings.Contains(r.Expr, "__NODE__") != r.Host {
			t.Errorf("%s: __NODE__ belongs to host rules only", r.UID)
		}

		// Groupings.
		bys := groupings(r.Expr, "by")
		for _, g := range bys {
			if !slices.Contains(g, "service_name") || slices.Contains(g, "instance") {
				t.Errorf("%s: by (%s) must keep service_name and drop instance", r.UID, strings.Join(g, ", "))
			}
		}
		for _, g := range groupings(r.Expr, "without") {
			if slices.Contains(g, "service_name") {
				t.Errorf("%s: without (%s) drops service_name", r.UID, strings.Join(g, ", "))
			}
		}
		if !r.Host && len(bys) == 0 && !strings.Contains(r.Expr, "/") && len(metricNames(r.Expr)) != 1 {
			t.Errorf("%s: an ungrouped expression must read one metric", r.UID)
		}

		// Placeholders survive the aggregation.
		for _, m := range labelRefRE.FindAllStringSubmatch(r.Summary+" "+r.Description, -1) {
			l := m[1]
			if len(bys) == 0 || l == "service_name" || strings.Contains(r.Expr, `"`+l+`"`) {
				continue
			}
			if !slices.ContainsFunc(bys, func(g []string) bool { return slices.Contains(g, l) }) {
				t.Errorf("%s: {{ $labels.%s }} is aggregated away", r.UID, l)
			}
		}

		// The new-series guard on every increase().
		for _, m := range increaseRE.FindAllStringSubmatch(r.Expr, -1) {
			x, w := m[1]+m[2], m[3]
			guard := "((" + x + " unless " + x + " offset " + w + ") and on (service_name) group by (service_name) (gossip_build_info{__SEL__} offset " + w + ")) or " + m[0]
			if !strings.Contains(r.Expr, guard) {
				t.Errorf("%s: increase(%s[%s]) without the new-series guard\n  want: %s", r.UID, x, w, guard)
			}
		}
		if strings.Contains(r.Expr, "increase(") != increaseRE.MatchString(r.Expr) {
			t.Errorf("%s: increase() over a selector without matchers braces", r.UID)
		}
	}

	// The rule labels: exactly the routing set.
	tf := readFile(t, alertingPath)
	m := regexp.MustCompile(`(?s)\n\s*labels = \{\n(.*?)\n\s*\}`).FindStringSubmatch(tf)
	if m == nil {
		t.Fatalf("%s: no labels block", alertingPath)
	}
	var keys []string
	for line := range strings.SplitSeq(m[1], "\n") {
		if k, _, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			keys = append(keys, strings.TrimSpace(k))
		}
	}
	slices.Sort(keys)
	if want := []string{"component", "deployment", "service", "severity"}; !slices.Equal(keys, want) {
		t.Errorf("%s: rule labels %v, want %v", alertingPath, keys, want)
	}
}

// TestTerraformReadsRules: alerting.tf turns the rules file into resources with every field.
func TestTerraformReadsRules(t *testing.T) {
	tf := readFile(t, alertingPath)
	for _, want := range []string{
		`file("${path.module}/../rules/gossip-rules.yaml")`,
		`replace(replace(r.expr, "__SEL__", local.selector), "__NODE__", var.node_selector)`,
		`selector = "service_name=~\"${var.gossip_service_name_regex}\""`,
		`if var.host_rules_enabled || !try(r.host, false)`,
		`r["for"]`,
	} {
		if !strings.Contains(tf, want) {
			t.Errorf("%s does not contain %s", alertingPath, want)
		}
	}
	fields := []string{"uid", "name", "group", "expr", "op", "threshold", "severity", "no_data_state", "summary", "description", "runbook"}
	for _, f := range fields {
		if !regexp.MustCompile(`\br\.` + f + `\b`).MatchString(tf) {
			t.Errorf("%s does not read the rule field %s", alertingPath, f)
		}
	}
	if d := readFile(t, dashboardTF); !strings.Contains(d, `/../dashboards/gossip-overview.json`) {
		t.Errorf("%s does not read the dashboard JSON", dashboardTF)
	}
}

// TestDeploymentTemplatePinned: the deployment label template is the consumer's, and every rule
// carries it.
func TestDeploymentTemplatePinned(t *testing.T) {
	tf := readFile(t, alertingPath)
	m := regexp.MustCompile(`\n\s*deployment_label = ("(?:[^"\\]|\\.)*")\n`).FindStringSubmatch(tf)
	if m == nil {
		t.Fatalf("%s: no deployment_label", alertingPath)
	}
	got, err := strconv.Unquote(m[1])
	if err != nil {
		t.Fatal(err)
	}
	if got != deploymentTemplate {
		t.Errorf("deployment template\n got: %s\nwant: %s", got, deploymentTemplate)
	}
	if !regexp.MustCompile(`\n\s*deployment\s*=\s*local\.deployment_label\n`).MatchString(tf) {
		t.Errorf("%s: the rules do not carry deployment = local.deployment_label", alertingPath)
	}
}

type panel struct {
	ID         int         `json:"id"`
	Title      string      `json:"title"`
	Type       string      `json:"type"`
	Datasource *datasource `json:"datasource"`
	Targets    []target    `json:"targets"`
	Panels     []panel     `json:"panels"`
}

type datasource struct {
	Type string `json:"type"`
	UID  string `json:"uid"`
}

type target struct {
	Datasource *datasource `json:"datasource"`
	Expr       string      `json:"expr"`
	Query      string      `json:"query"`
	QueryType  string      `json:"queryType"`
	Interval   string      `json:"interval"`
	Exemplar   bool        `json:"exemplar"`
	RefID      string      `json:"refId"`
}

type variable struct {
	Name       string          `json:"name"`
	Type       string          `json:"type"`
	Query      json.RawMessage `json:"query"`
	Definition string          `json:"definition"`
	AllValue   string          `json:"allValue"`
	Current    struct {
		Value any `json:"value"`
	} `json:"current"`
}

type dashboard struct {
	UID        string  `json:"uid"`
	Title      string  `json:"title"`
	Panels     []panel `json:"panels"`
	Templating struct {
		List []variable `json:"list"`
	} `json:"templating"`
}

// The metrics docs/telemetry-design.md §3 and §4 add; each must be on a panel.
var newMetrics = []string{
	"sip_post_dial_delay_seconds", "sip_answer_delay_seconds", "sip_setup_to_first_audio_seconds",
	"sip_media_ws_connect_seconds", "sip_call_rtp_loss_ratio", "sip_call_rtp_max_jitter_seconds",
	"sip_call_media_ws_losses", "sip_callback_attempts", "sip_callback_attempt_seconds",
	"sip_inbound_offer_seconds", "sip_recording_upload_seconds", "sip_recording_size_bytes",
	"sip_trunk_probes_total", "sip_trunk_probe_seconds", "sip_channel_limit",
	"gossip_process_start_time_seconds", "gossip_process_open_fds", "gossip_process_max_fds",
	"gossip_go_goroutines", "gossip_go_memory_heap_bytes",
	"gossip_otel_exported_total", "gossip_otel_dropped_total", "gossip_otel_export_failures_total",
	"gossip_otel_queue_items",
}

// TestDashboard: uid, datasource variables, the service_name variable's All value against the
// Terraform default, every Prometheus query's names and labels, the service_name selector on every
// query (Prometheus, Loki and TraceQL), the 1m minimum step and 5m windows, exemplars on latency
// histograms, and every new metric on a panel.
func TestDashboard(t *testing.T) {
	raw := readFile(t, dashboardPath)
	var d dashboard
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		t.Fatalf("%s: %v", dashboardPath, err)
	}
	if d.UID != "gossip-overview" || d.Title == "" {
		t.Errorf("uid %q, title %q", d.UID, d.Title)
	}
	series := otlpSeries()
	never := func(string) bool { return false }

	vars := map[string]variable{}
	for _, v := range d.Templating.List {
		vars[v.Name] = v
	}
	for name, ds := range map[string][2]string{
		"prom": {"prometheus", "grafanacloud-prom"}, "loki": {"loki", "grafanacloud-logs"}, "tempo": {"tempo", "grafanacloud-traces"},
	} {
		v, ok := vars[name]
		var q string
		_ = json.Unmarshal(v.Query, &q)
		if !ok || v.Type != "datasource" || q != ds[0] || v.Current.Value != ds[1] {
			t.Errorf("datasource variable %s: want type datasource, query %s, default %s", name, ds[0], ds[1])
		}
		// dashboard.tf swaps the quoted default for the module's variable: it must appear only
		// in the variable's current text and value.
		if n := strings.Count(raw, `"`+ds[1]+`"`); n != 2 {
			t.Errorf(`"%s" appears %d times in %s, want 2 (the %s variable's text and value)`, ds[1], n, dashboardPath, name)
		}
	}
	if got, want := vars["service_name"].AllValue, tfDefault(t, "gossip_service_name_regex"); got != want {
		t.Errorf("service_name variable: All value %q, Terraform default %q", got, want)
	}
	for _, name := range []string{"environment", "service_name", "consumer", "trunk", "call_id", "trace_id"} {
		if _, ok := vars[name]; !ok {
			t.Errorf("no %s variable", name)
		}
	}
	labelValuesRE := regexp.MustCompile(`^label_values\((.*), *([a-z_]+)\)$`)
	for _, v := range d.Templating.List {
		if v.Type != "query" {
			continue
		}
		m := labelValuesRE.FindStringSubmatch(v.Definition)
		if m == nil {
			t.Errorf("variable %s: definition %q is not label_values(selector, label)", v.Name, v.Definition)
			continue
		}
		for _, p := range checkExpr(`sum by (`+m[2]+`) (`+m[1]+`)`, series, never, promotedLabels) {
			t.Errorf("variable %s: %s", v.Name, p)
		}
		if !strings.Contains(m[1], `service_name=~"`) {
			t.Errorf("variable %s: no service_name selector", v.Name)
		}
	}

	seen := map[string]bool{}
	ids := map[int]bool{}
	var walk func([]panel)
	walk = func(ps []panel) {
		for _, p := range ps {
			if ids[p.ID] {
				t.Errorf("duplicate panel id %d", p.ID)
			}
			ids[p.ID] = true
			walk(p.Panels)
			for _, tg := range p.Targets {
				ds := tg.Datasource
				if ds == nil {
					ds = p.Datasource
				}
				if ds == nil {
					t.Errorf("%q %s: no datasource", p.Title, tg.RefID)
					continue
				}
				where := "panel " + strconv.Quote(p.Title) + " " + tg.RefID
				switch ds.Type {
				case "prometheus":
					if ds.UID != "${prom}" {
						t.Errorf("%s: datasource %q, want ${prom}", where, ds.UID)
					}
					checkPromTarget(t, where, tg, series, seen)
				case "loki":
					if ds.UID != "${loki}" || !strings.Contains(tg.Expr, `service_name=~"$service_name"`) {
						t.Errorf("%s: Loki query without ${loki} or the service_name selector: %s", where, tg.Expr)
					}
				case "tempo":
					if ds.UID != "${tempo}" || tg.QueryType != "traceql" || !strings.Contains(tg.Query, `resource.service.name =~ "${service_name:regex}"`) {
						t.Errorf("%s: TraceQL query without ${tempo} or the service_name selector: %s", where, tg.Query)
					}
				default:
					t.Errorf("%s: datasource type %q", where, ds.Type)
				}
			}
		}
	}
	walk(d.Panels)
	for _, m := range newMetrics {
		if !seen[m] {
			t.Errorf("new metric %s is on no panel", m)
		}
		if _, ok := series[m]; !ok {
			if _, ok := series[m+"_bucket"]; !ok {
				t.Errorf("new metric %s is not in the telemetry table", m)
			}
		}
	}
	if !strings.Contains(raw, "${__value.raw}") || !strings.Contains(raw, `"byName"`) {
		t.Error("no trace id link from the log lines")
	}
}

func checkPromTarget(t *testing.T, where string, tg target, series map[string][]string, seen map[string]bool) {
	t.Helper()
	never := func(string) bool { return false }
	for _, p := range checkExpr(tg.Expr, series, never, promotedLabels) {
		t.Errorf("%s: %s\n  expr: %s", where, p, tg.Expr)
	}
	if tg.Interval != "1m" {
		t.Errorf("%s: interval %q, want the 1m minimum step", where, tg.Interval)
	}
	for _, m := range durationRE.FindAllStringSubmatch(tg.Expr, -1) {
		if d, err := model.ParseDuration(m[1]); err != nil || d < model.Duration(5*60e9) {
			t.Errorf("%s: window [%s] is shorter than 5m (60 s export)", where, m[1])
		}
	}
	for _, m := range metricNames(tg.Expr) {
		re := regexp.MustCompile(`(?:^|[^a-zA-Z0-9_:])` + regexp.QuoteMeta(m) + `(\{[^}]*\})?(?:[^a-zA-Z0-9_:]|$)`)
		for _, occ := range re.FindAllStringSubmatch(tg.Expr, -1) {
			if !strings.Contains(occ[1], `service_name=~"$service_name"`) || !strings.Contains(occ[1], `deployment_environment=~"$environment"`) {
				t.Errorf("%s: %s%s without the service_name and environment selectors", where, m, occ[1])
			}
		}
		base := m
		for _, suf := range []string{"_bucket", "_sum", "_count"} {
			if b, ok := strings.CutSuffix(m, suf); ok {
				if _, hist := series[b+"_bucket"]; hist {
					base = b
				}
			}
		}
		seen[base] = true
		if strings.HasSuffix(m, "_seconds_bucket") && !tg.Exemplar {
			t.Errorf("%s: latency histogram %s without exemplars", where, base)
		}
	}
}

// TestRenderPromtool writes the rules, tokens replaced with the Terraform defaults, as a
// Prometheus rule file (to -out, for `promtool check rules` in CI), and reads it back.
func TestRenderPromtool(t *testing.T) {
	type promRule struct {
		Alert       string            `yaml:"alert"`
		Expr        string            `yaml:"expr"`
		For         string            `yaml:"for"`
		Labels      map[string]string `yaml:"labels"`
		Annotations map[string]string `yaml:"annotations"`
	}
	type promGroup struct {
		Name  string     `yaml:"name"`
		Rules []promRule `yaml:"rules"`
	}
	var groups []promGroup
	index := map[string]int{}
	sym := map[string]string{"gt": ">", "lt": "<"}
	for _, r := range loadRules(t) {
		i, ok := index[r.Group]
		if !ok {
			i = len(groups)
			index[r.Group] = i
			groups = append(groups, promGroup{Name: "gossip-grafana." + r.Group})
		}
		groups[i].Rules = append(groups[i].Rules, promRule{
			Alert:       r.Name,
			Expr:        "(" + substitute(t, r.Expr) + ") " + sym[r.Op] + " " + strconv.FormatFloat(r.Threshold, 'g', -1, 64),
			For:         r.For,
			Labels:      map[string]string{"severity": r.Severity, "service": "gossip", "component": r.Group},
			Annotations: map[string]string{"summary": r.Summary, "description": r.Description},
		})
	}
	out, err := yaml.Marshal(map[string][]promGroup{"groups": groups})
	if err != nil {
		t.Fatal(err)
	}
	path := *renderOut
	if path == "" {
		path = filepath.Join(t.TempDir(), "grafana-rules.yml")
	}
	if err := os.WriteFile(path, out, 0o644); err != nil {
		t.Fatal(err)
	}
	var back struct {
		Groups []promGroup `yaml:"groups"`
	}
	if err := yaml.Unmarshal(out, &back); err != nil || len(back.Groups) != len(groups) {
		t.Fatalf("rendered file does not read back: %v", err)
	}
	t.Logf("wrote %s (%d groups)", path, len(groups))
}
