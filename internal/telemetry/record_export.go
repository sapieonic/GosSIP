package telemetry

import "go.opentelemetry.io/otel/attribute"

// ObserveExport exposes the OTLP export statistics (design §4): stats is read
// once per collection, and its cumulative counts become gossip_otel_exported_total,
// gossip_otel_dropped_total and gossip_otel_export_failures_total, and the queue
// lengths gossip_otel_queue_items. Pass (*OTel).Stats; the exporters never call
// into Metrics. Only the first call registers; later calls, a nil m and a nil
// stats do nothing. stats must be fast and must not record into m.
func (m *Metrics) ObserveExport(stats func() []SignalStats) {
	if m == nil || stats == nil {
		return
	}
	first := false
	m.exportOnce.Do(func() { first = true })
	if !first {
		return
	}
	m.OnCollect(func() { m.setExportStats(stats()) })
}

// exportKey names one export-health series: a signal and, for the by-reason families, a
// reason.
type exportKey struct {
	id             id
	signal, reason string
}

// exportSets holds the attribute set of every export-health series, built once: the
// signals, reasons and consumer are constants.
var exportSets = func() map[exportKey]attribute.Set {
	out := map[exportKey]attribute.Set{}
	for _, sig := range []string{SignalTraces, SignalLogs, SignalMetrics} {
		for _, i := range []id{mOTelExported, mOTelQueueItems} {
			out[exportKey{i, sig, ""}] = attrs(i, []string{ConsumerNone, sig})
		}
		for _, r := range dropReasons {
			out[exportKey{mOTelDropped, sig, r}] = attrs(mOTelDropped, []string{ConsumerNone, sig, r})
		}
		for _, r := range failureReasons {
			out[exportKey{mOTelExportFailures, sig, r}] = attrs(mOTelExportFailures, []string{ConsumerNone, sig, r})
		}
	}
	return out
}()

// exportSet is the attribute set of series i for signal and reason ("" for none).
func exportSet(i id, signal, reason string) attribute.Set {
	if s, ok := exportSets[exportKey{i, signal, reason}]; ok {
		return s
	}
	if reason == "" {
		return attrs(i, []string{ConsumerNone, signal})
	}
	return attrs(i, []string{ConsumerNone, signal, reason})
}

// setExportStats replaces every export-health series with the values of s.
func (m *Metrics) setExportStats(s []SignalStats) {
	exported := make([]gaugeSeries, 0, len(s))
	queued := make([]gaugeSeries, 0, len(s))
	var dropped, failures []gaugeSeries
	for _, sig := range s {
		c := sig.Signal
		exported = append(exported, gaugeSeries{set: exportSet(mOTelExported, c, ""), v: float64(sig.Exported)})
		for reason, n := range sig.Dropped {
			dropped = append(dropped, gaugeSeries{set: exportSet(mOTelDropped, c, reason), v: float64(n)})
		}
		for reason, n := range sig.Failures {
			failures = append(failures, gaugeSeries{set: exportSet(mOTelExportFailures, c, reason), v: float64(n)})
		}
		if sig.Queued >= 0 {
			queued = append(queued, gaugeSeries{set: exportSet(mOTelQueueItems, c, ""), v: float64(sig.Queued)})
		}
	}
	m.gauges[mOTelExported].replace(exported)
	m.gauges[mOTelDropped].replace(dropped)
	m.gauges[mOTelExportFailures].replace(failures)
	m.gauges[mOTelQueueItems].replace(queued)
}
