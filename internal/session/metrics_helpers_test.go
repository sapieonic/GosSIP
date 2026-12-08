package session

import (
	"testing"

	"github.com/sapieonic/gossip/internal/telemetry"
)

// withMetrics gives the rig a real metrics registry, read back with counterSum.
func withMetrics(t *testing.T, m **telemetry.Metrics) func(*Config, *Deps) {
	t.Helper()
	mt, err := telemetry.New(telemetry.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mt.Shutdown(t.Context()) })
	*m = mt
	return func(_ *Config, d *Deps) { d.Metrics = mt }
}

// counterSum adds every series of a counter whose labels include want.
func counterSum(t *testing.T, m *telemetry.Metrics, name string, want map[string]string) float64 {
	t.Helper()
	mfs, err := m.Gatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	var sum float64
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
	series:
		for _, s := range mf.GetMetric() {
			labels := map[string]string{}
			for _, l := range s.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			for k, v := range want {
				if labels[k] != v {
					continue series
				}
			}
			sum += s.GetCounter().GetValue()
		}
	}
	return sum
}
