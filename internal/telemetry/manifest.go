package telemetry

import (
	"fmt"
	"strconv"
	"strings"
)

// RenderManifest renders the metric table as the Markdown manifest committed
// at docs/metrics.md.
func RenderManifest() string {
	var b strings.Builder
	b.WriteString("# Metrics\n\n")
	b.WriteString("<!-- Generated from internal/telemetry/table.go. Do not edit by hand:\n")
	b.WriteString("     go test ./internal/telemetry -run TestManifest -update -->\n\n")
	b.WriteString("Served in Prometheus text format at `GET /metrics` on the ops address. ")
	b.WriteString("Every metric except `gossip_build_info` carries a `consumer` label; samples that belong to no consumer use `none`, ")
	b.WriteString("samples whose consumer could not be determined use `unknown`. ")
	b.WriteString("A `trunk` label is the consumer-chosen trunk id (`none` when there is no trunk); it is bounded by `MAX_TRUNKS` ")
	b.WriteString("per consumer (default 50) and appears only on trunk-level (state, registration, probes), INVITE, final-response, ")
	b.WriteString("RTP packet/jitter, call-setup (post-dial, answer, first audio) and per-call media-summary (loss, jitter) families. ")
	b.WriteString("Histograms are exposed with the usual `_bucket`, `_sum` and `_count` series. ")
	b.WriteString("The `gossip_otel_*` families exist only while OTLP export is on.\n\n")
	b.WriteString("| Name | Type | Unit | Labels | Help |\n")
	b.WriteString("|---|---|---|---|---|\n")
	for _, d := range table {
		labels := make([]string, len(d.Labels))
		for i, l := range d.Labels {
			labels[i] = "`" + l + "`"
		}
		fmt.Fprintf(&b, "| `%s` | %s | `%s` | %s | %s |\n",
			d.Name, d.Kind, d.Unit, strings.Join(labels, ", "), strings.ReplaceAll(d.Help, "|", `\|`))
	}
	b.WriteString("\n## Histogram buckets\n\n")
	b.WriteString("| Name | Unit | Upper bounds |\n|---|---|---|\n")
	for _, d := range table {
		if d.Kind != Histogram {
			continue
		}
		bounds := make([]string, len(d.Buckets))
		for i, v := range d.Buckets {
			bounds[i] = strconv.FormatFloat(v, 'f', -1, 64)
		}
		fmt.Fprintf(&b, "| `%s` | `%s` | %s |\n", d.Name, d.Unit, strings.Join(bounds, ", "))
	}
	return b.String()
}
