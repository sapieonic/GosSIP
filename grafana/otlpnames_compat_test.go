package grafana_test

// MERGE NOTE (P6 → P5.2): this file stands in for telemetry.OTLPSeries and telemetry.CheckExpr
// (internal/telemetry/otlpnames.go and rulecheck.go), which P5.2 adds in parallel. Once they are
// merged, delete this file and declare in grafana_test.go:
//
//	var (
//		otlpSeries = telemetry.OTLPSeries
//		checkExpr  = telemetry.CheckExpr
//	)
//
// and, if P5.2's telemetry.MimirLabels is the same set, use it for promotedLabels.
// The names are computed as docs/telemetry-design.md §5 says Mimir computes them, and the checker
// is the one of internal/telemetry/alerts_test.go with the external-metric test and the extra
// labels as arguments (P5.2's exported signature).

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/prometheus/otlptranslator"

	"github.com/sapieonic/gossip/internal/telemetry"
)

var (
	otlpSeries = compatOTLPSeries
	checkExpr  = compatCheckExpr
)

// compatOTLPName returns the name Mimir gives a table row's metric after OTLP ingestion.
func compatOTLPName(d telemetry.Def) string {
	var typ otlptranslator.MetricType
	switch d.Kind {
	case telemetry.Counter, telemetry.ObservedCounter:
		typ = otlptranslator.MetricTypeMonotonicCounter
	case telemetry.UpDown:
		typ = otlptranslator.MetricTypeNonMonotonicCounter
	case telemetry.Gauge:
		typ = otlptranslator.MetricTypeGauge
	case telemetry.Histogram:
		typ = otlptranslator.MetricTypeHistogram
	}
	namer := otlptranslator.MetricNamer{WithMetricSuffixes: true, UTF8Allowed: false}
	name, err := namer.Build(otlptranslator.Metric{Name: d.Name, Unit: d.Unit, Type: typ})
	if err != nil {
		panic(fmt.Sprintf("%s: %v", d.Name, err))
	}
	return name
}

// compatOTLPSeries maps every series name GosSIP's metrics have in Mimir to its labels
// (histograms expanded to _bucket with le, _sum and _count).
func compatOTLPSeries() map[string][]string {
	out := map[string][]string{}
	for _, d := range telemetry.Definitions() {
		name := compatOTLPName(d)
		out[name] = d.Labels
		if d.Kind == telemetry.Histogram {
			out[name+"_bucket"] = append(slices.Clone(d.Labels), "le")
			out[name+"_sum"] = d.Labels
			out[name+"_count"] = d.Labels
		}
	}
	return out
}

// PromQL words that are not metric names.
var compatPromQLWords = map[string]bool{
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
	compatSelectorRE = regexp.MustCompile(`([a-zA-Z_:][a-zA-Z0-9_:]*)?\s*\{([^}]*)\}`)
	compatMatcherRE  = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)\s*(=~|!~|!=|=)\s*"`)
	compatGroupingRE = regexp.MustCompile(`\b(by|without|on|ignoring|group_left|group_right)\s*\(([^)]*)\)`)
	compatStringRE   = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	compatRangeRE    = regexp.MustCompile(`\[[^\]]*\]`)
	compatIdentRE    = regexp.MustCompile(`(?:^|[^a-zA-Z0-9_:.])([a-zA-Z_:][a-zA-Z0-9_:]*)`)
)

// compatCheckExpr returns the problems of one PromQL expression: metric names that are not
// exposed (and not external), and label names a selector or grouping uses that the metrics of
// the expression do not have (extraLabels are on every series).
func compatCheckExpr(expr string, exposed map[string][]string, external func(name string) bool, extraLabels []string) []string {
	var problems []string
	used := map[string]bool{}
	var known []string
	for _, m := range compatSelectorRE.FindAllStringSubmatch(expr, -1) {
		name := m[1]
		labels, ok := exposed[name]
		if name == "" || !ok {
			continue
		}
		for _, k := range compatMatcherRE.FindAllStringSubmatch(m[2], -1) {
			if !slices.Contains(labels, k[1]) && !slices.Contains(extraLabels, k[1]) {
				problems = append(problems, fmt.Sprintf("%s has no label %q", name, k[1]))
			}
		}
	}
	rest := compatSelectorRE.ReplaceAllString(expr, "$1 ")
	rest = compatStringRE.ReplaceAllString(rest, " ")
	rest = compatRangeRE.ReplaceAllString(rest, " ")
	var grouping []string
	for _, g := range compatGroupingRE.FindAllStringSubmatch(rest, -1) {
		for l := range strings.SplitSeq(g[2], ",") {
			if l = strings.TrimSpace(l); l != "" {
				grouping = append(grouping, l)
			}
		}
	}
	rest = compatGroupingRE.ReplaceAllString(rest, " ")
	ext := false
	for _, m := range compatIdentRE.FindAllStringSubmatch(rest, -1) {
		name := m[1]
		if compatPromQLWords[name] || used[name] {
			continue
		}
		used[name] = true
		switch labels, ok := exposed[name]; {
		case ok:
			known = append(known, labels...)
		case external != nil && external(name):
			ext = true
		default:
			problems = append(problems, fmt.Sprintf("unknown metric %q", name))
		}
	}
	if !ext {
		for _, l := range grouping {
			if !slices.Contains(known, l) && !slices.Contains(extraLabels, l) {
				problems = append(problems, fmt.Sprintf("grouping label %q is on none of the metrics", l))
			}
		}
	}
	if len(used) == 0 {
		problems = append(problems, "no metric")
	}
	return problems
}
