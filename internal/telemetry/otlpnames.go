package telemetry

import (
	"slices"

	"github.com/prometheus/otlptranslator"
)

// mimirNamer is the translation Grafana Cloud Mimir applies to OTLP metric
// names by default (design §5): underscore escaping, with unit and type
// suffixes.
var mimirNamer = otlptranslator.NewMetricNamer("", otlptranslator.UnderscoreEscapingWithSuffixes)

// mimirLabelNamer escapes label names as Mimir does for OTLP.
var mimirLabelNamer = otlptranslator.LabelNamer{}

// MimirLabels are the labels Mimir adds to every GosSIP series received over
// OTLP: the promoted resource attributes service.name and
// deployment.environment, job (= service_name; no service.namespace is set)
// and instance (= service.instance.id, the boot id).
var MimirLabels = []string{"service_name", "deployment_environment", "job", "instance"}

// otlpType is the OTLP data type the SDK exports a metric of kind k as.
func otlpType(k Kind) otlptranslator.MetricType {
	switch k {
	case Counter, ObservedCounter:
		return otlptranslator.MetricTypeMonotonicCounter
	case UpDown:
		return otlptranslator.MetricTypeNonMonotonicCounter
	case Gauge:
		return otlptranslator.MetricTypeGauge
	case Histogram:
		return otlptranslator.MetricTypeHistogram
	}
	return otlptranslator.MetricTypeUnknown
}

// OTLPName returns the name Mimir gives d when it arrives over OTLP, computed
// with the same otlptranslator rules: monotonic counters end in _total once,
// unit s adds _seconds and By _bytes unless the name has that token, a braced
// unit adds nothing and a gauge with unit 1 gets _ratio. For a histogram it is
// the family name (the series add _bucket, _sum and _count). GosSIP keeps it
// equal to d.Name (TestOTLPNamesEqualPrometheusNames).
func OTLPName(d Def) string {
	name, err := mimirNamer.Build(otlptranslator.Metric{Name: d.Name, Unit: d.Unit, Type: otlpType(d.Kind)})
	if err != nil {
		return d.Name // only for an empty or invalid name, which the table never has
	}
	return name
}

// OTLPLabel returns the label name Mimir gives the attribute key k.
func OTLPLabel(k string) string {
	name, err := mimirLabelNamer.Build(k)
	if err != nil {
		return k
	}
	return name
}

// OTLPSeries maps every series name GosSIP sends over OTLP, as Mimir names it,
// to its label names (MimirLabels not included). Histograms are expanded into
// _bucket (with le), _sum and _count.
func OTLPSeries() map[string][]string {
	out := make(map[string][]string, 2*len(table))
	for _, d := range table {
		labels := make([]string, len(d.Labels))
		for i, l := range d.Labels {
			labels[i] = OTLPLabel(l)
		}
		name := OTLPName(d)
		if d.Kind != Histogram {
			out[name] = labels
			continue
		}
		out[name+"_bucket"] = append(slices.Clone(labels), "le")
		out[name+"_sum"] = labels
		out[name+"_count"] = labels
	}
	return out
}
