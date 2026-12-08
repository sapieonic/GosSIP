package app

import (
	"testing"

	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/internal/telemetry"
)

// A recording given up by the uploader is counted in sip_recording_give_ups_total.
func TestRecordingMetricsCountGiveUps(t *testing.T) {
	m, err := telemetry.New(telemetry.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Shutdown(t.Context()) })
	obs := &lateRecordingObserver{metrics: m}
	obs.GaveUp(recording.SpoolItem{Consumer: "agency"}, nil)
	mfs, err := m.Gatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "sip_recording_give_ups_total" {
			continue
		}
		for _, s := range mf.GetMetric() {
			if s.GetCounter().GetValue() == 1 && s.GetLabel()[0].GetValue() == "agency" {
				return
			}
		}
	}
	t.Fatal("sip_recording_give_ups_total{consumer=agency} not 1")
}
