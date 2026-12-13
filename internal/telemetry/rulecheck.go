package telemetry

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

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

// CheckExpr returns the problems of one PromQL expression (an alert rule or a dashboard
// query): metric names that are not in exposed and for which external is false, and label
// names a selector or grouping uses that the metrics of the expression do not have.
// exposed maps series names to their labels (OTLPSeries for Mimir, the Prometheus page's
// families for a scrape); extraLabels are labels every series has besides its own (job and
// instance on a scrape, MimirLabels over OTLP). An expression that reads an external metric
// is not checked for its grouping labels. A nil external treats no name as external.
func CheckExpr(expr string, exposed map[string][]string, external func(name string) bool, extraLabels []string) []string {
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
			if !slices.Contains(labels, k[1]) && !slices.Contains(extraLabels, k[1]) {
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
	readsExternal := false
	for _, m := range identRE.FindAllStringSubmatch(rest, -1) {
		name := m[1]
		if promqlWords[name] || used[name] {
			continue
		}
		used[name] = true
		switch labels, ok := exposed[name]; {
		case ok:
			known = append(known, labels...)
		case external != nil && external(name):
			readsExternal = true
		default:
			problems = append(problems, fmt.Sprintf("unknown metric %q", name))
		}
	}
	if !readsExternal {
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
