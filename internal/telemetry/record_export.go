package telemetry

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

// setExportStats replaces every export-health series with the values of s.
func (m *Metrics) setExportStats(s []SignalStats) {
	exported := make([]gaugeSeries, 0, len(s))
	queued := make([]gaugeSeries, 0, len(s))
	var dropped, failures []gaugeSeries
	for _, sig := range s {
		c := sig.Signal
		exported = append(exported, gaugeSeries{set: attrs(mOTelExported, []string{ConsumerNone, c}), v: float64(sig.Exported)})
		for reason, n := range sig.Dropped {
			dropped = append(dropped, gaugeSeries{set: attrs(mOTelDropped, []string{ConsumerNone, c, reason}), v: float64(n)})
		}
		for reason, n := range sig.Failures {
			failures = append(failures, gaugeSeries{set: attrs(mOTelExportFailures, []string{ConsumerNone, c, reason}), v: float64(n)})
		}
		if sig.Queued >= 0 {
			queued = append(queued, gaugeSeries{set: attrs(mOTelQueueItems, []string{ConsumerNone, c}), v: float64(sig.Queued)})
		}
	}
	m.gauges[mOTelExported].replace(exported)
	m.gauges[mOTelDropped].replace(dropped)
	m.gauges[mOTelExportFailures].replace(failures)
	m.gauges[mOTelQueueItems].replace(queued)
}
