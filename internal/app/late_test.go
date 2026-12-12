package app

import (
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/telemetry/adapters"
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

// histCount returns the total sample count of the histogram series of name whose labels
// include want.
func histCount(t *testing.T, m *telemetry.Metrics, name string, want map[string]string) uint64 {
	t.Helper()
	mfs, err := m.Gatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	var n uint64
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
	next:
		for _, s := range mf.GetMetric() {
			for _, l := range s.GetLabel() {
				if v, ok := want[l.GetName()]; ok && v != l.GetValue() {
					continue next
				}
			}
			n += s.GetHistogram().GetSampleCount()
		}
	}
	return n
}

// Each upload attempt reaches sip_recording_upload_seconds, before and after the call
// manager's observer is bound, and a stored recording its size.
func TestRecordingMetricsAttemptsAndSize(t *testing.T) {
	m, err := telemetry.New(telemetry.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Shutdown(t.Context()) })
	obs := &lateRecordingObserver{metrics: m}
	ao, ok := recording.Observer(obs).(interface {
		UploadAttempt(recording.SpoolItem, bool, time.Duration)
	})
	if !ok {
		t.Fatal("the uploader's observer does not take upload attempts")
	}
	it := recording.SpoolItem{Consumer: "agency", SizeBytes: 3 << 20}
	ao.UploadAttempt(it, false, 2*time.Second)
	obs.set(recordingMetrics{m}) // as buildCalls binds the manager's observer
	ao.UploadAttempt(it, true, time.Second)
	obs.Uploaded(it, 2, time.Minute)
	if n := histCount(t, m, "sip_recording_upload_seconds", map[string]string{"consumer": "agency", "result": "failed"}); n != 1 {
		t.Errorf("failed attempts %d, want 1", n)
	}
	if n := histCount(t, m, "sip_recording_upload_seconds", map[string]string{"consumer": "agency", "result": "ok"}); n != 1 {
		t.Errorf("ok attempts %d, want 1", n)
	}
	if n := histCount(t, m, "sip_recording_size_bytes", map[string]string{"consumer": "agency"}); n != 1 {
		t.Errorf("sizes %d, want 1", n)
	}
}

// The dispatcher's observer forwards each attempt to the metrics adapter.
func TestShutdownDropsForwardsAttempts(t *testing.T) {
	m, err := telemetry.New(telemetry.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Shutdown(t.Context()) })
	o := &shutdownDrops{next: adapters.Callbacks(m)}
	o.Attempted(callbacks.Delivery{Consumer: "agency", Event: "answer"}, true, 50*time.Millisecond)
	(&shutdownDrops{next: &nopObserver{}}).Attempted(callbacks.Delivery{}, true, 0) // not an attempt observer
	if n := histCount(t, m, "sip_callback_attempt_seconds", map[string]string{"consumer": "agency", "result": "ok"}); n != 1 {
		t.Errorf("attempts %d, want 1", n)
	}
}
