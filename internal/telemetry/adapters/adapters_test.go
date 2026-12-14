package adapters

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/limits"
	"github.com/sapieonic/gossip/internal/rtp"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/trunks"
	"github.com/sapieonic/gossip/internal/ws"
)

func newMetrics(t *testing.T) *telemetry.Metrics {
	t.Helper()
	m, err := telemetry.New(telemetry.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Shutdown(context.Background()) })
	return m
}

// value returns the sample of name whose labels include labels; histograms
// return their sample count. ok is false when there is none.
func value(t *testing.T, m *telemetry.Metrics, name string, labels map[string]string) (float64, bool) {
	t.Helper()
	fams, err := m.Gatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fams {
		if f.GetName() != name {
			continue
		}
	next:
		for _, mt := range f.GetMetric() {
			for _, l := range mt.GetLabel() {
				if want, ok := labels[l.GetName()]; ok && want != l.GetValue() {
					continue next
				}
			}
			return metricValue(mt), true
		}
	}
	return 0, false
}

func metricValue(mt *dto.Metric) float64 {
	switch {
	case mt.GetCounter() != nil:
		return mt.GetCounter().GetValue()
	case mt.GetGauge() != nil:
		return mt.GetGauge().GetValue()
	case mt.GetHistogram() != nil:
		return float64(mt.GetHistogram().GetSampleCount())
	}
	return 0
}

func expect(t *testing.T, m *telemetry.Metrics, name string, labels map[string]string, want float64) {
	t.Helper()
	got, ok := value(t, m, name, labels)
	if !ok || got != want {
		t.Errorf("%s%v = %v (found %v), want %v", name, labels, got, ok, want)
	}
}

func TestCallbacksObserver(t *testing.T) {
	m := newMetrics(t)
	o := Callbacks(m)
	d := callbacks.Delivery{Consumer: "acme", Event: "answer", CallID: "never-a-label", Attempt: 2, Elapsed: 300 * time.Millisecond}
	o.Delivered(d)
	o.Retried(d, "http_5xx")
	o.Dropped(d, callbacks.DropExpired)
	o.Dropped(callbacks.Delivery{Consumer: "acme", Event: "hangup"}, callbacks.DropQueueFull) // before any attempt
	expect(t, m, "sip_callbacks_delivered_total", map[string]string{"consumer": "acme", "event": "answer"}, 1)
	expect(t, m, "sip_callback_delivery_seconds", map[string]string{"consumer": "acme"}, 1)
	expect(t, m, "sip_callbacks_retried_total", map[string]string{"reason": "http_5xx"}, 1)
	expect(t, m, "sip_callbacks_dropped_total", map[string]string{"reason": "retries_exhausted"}, 1)
	// Attempts per callback at its final outcome.
	expect(t, m, "sip_callback_attempts", map[string]string{"consumer": "acme", "event": "answer", "outcome": "delivered"}, 1)
	expect(t, m, "sip_callback_attempts", map[string]string{"consumer": "acme", "event": "answer", "outcome": "dropped"}, 1)
	expect(t, m, "sip_callback_attempts", map[string]string{"consumer": "acme", "event": "hangup", "outcome": "dropped"}, 1)
	sum := histogramSum(t, m, "sip_callback_attempts", map[string]string{"event": "answer", "outcome": "delivered"})
	if sum != 2 {
		t.Errorf("delivered after %v attempts, want 2", sum)
	}

	// Each attempt, through the optional AttemptObserver.
	ao, ok := o.(interface {
		Attempted(callbacks.Delivery, bool, time.Duration)
	})
	if !ok {
		t.Fatal("the callbacks observer does not record attempts")
	}
	ao.Attempted(d, true, 80*time.Millisecond)
	ao.Attempted(d, false, 5*time.Second)
	expect(t, m, "sip_callback_attempt_seconds", map[string]string{"consumer": "acme", "event": "answer", "result": "ok"}, 1)
	expect(t, m, "sip_callback_attempt_seconds", map[string]string{"consumer": "acme", "event": "answer", "result": "failed"}, 1)
}

func histogramSum(t *testing.T, m *telemetry.Metrics, name string, labels map[string]string) float64 {
	t.Helper()
	fams, err := m.Gatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fams {
		if f.GetName() != name {
			continue
		}
	next:
		for _, mt := range f.GetMetric() {
			for _, l := range mt.GetLabel() {
				if want, ok := labels[l.GetName()]; ok && want != l.GetValue() {
					continue next
				}
			}
			return mt.GetHistogram().GetSampleSum()
		}
	}
	t.Fatalf("no %s%v", name, labels)
	return 0
}

func TestMediaAndWSHooks(t *testing.T) {
	m := newMetrics(t)
	h := WSHooks(m, "acme")
	h.OnDropped(3)
	h.OnInvalid(ws.InvalidJSON)
	MediaHooks(m, "acme").OnPlayoutDrop(2)
	MediaHooks(m, "acme").OnGapDrop(4)
	expect(t, m, "sip_media_ws_dropped_frames_total", map[string]string{"consumer": "acme", "direction": "to_consumer"}, 7)
	expect(t, m, "sip_media_ws_dropped_frames_total", map[string]string{"consumer": "acme", "direction": "to_trunk"}, 2)
	expect(t, m, "sip_media_ws_invalid_frames_total", map[string]string{"reason": "malformed_json"}, 1)
}

func TestSIPDrop(t *testing.T) {
	m := newMetrics(t)
	SIPDrop(m)(netip.MustParseAddr("203.0.113.9"), sip.UDP, "unknown_source")
	expect(t, m, "sip_unknown_source_drops_total",
		map[string]string{"consumer": "none", "transport": "udp", "reason": "unknown_source"}, 1)
}

func TestTrunkHooks(t *testing.T) {
	m := newMetrics(t)
	k := core.TrunkKey{Consumer: "acme", ID: "t1"}
	on := TrunkStateChange(m)
	on(k, trunks.StateChange{From: trunks.StateUnknown, To: trunks.StateUp})
	expect(t, m, "sip_trunk_up", map[string]string{"consumer": "acme", "trunk": "t1"}, 1)
	on(k, trunks.StateChange{From: trunks.StateUp, To: trunks.StateDown})
	expect(t, m, "sip_trunk_up", map[string]string{"trunk": "t1"}, 0)
	TrunkDeleted(m)(k)
	if _, ok := value(t, m, "sip_trunk_up", map[string]string{"trunk": "t1"}); ok {
		t.Error("deleted trunk still exposed")
	}
	RegisterFailure(m, k, trunks.ResultTimeout)
	expect(t, m, "sip_register_failures_total", map[string]string{"trunk": "t1", "reason": "timeout"}, 1)
}

func TestTrunkProbe(t *testing.T) {
	m := newMetrics(t)
	obs := TrunkProbe(m)
	k := core.TrunkKey{Consumer: "acme", ID: "t1"}
	obs(k, trunks.KindOptions, trunks.Outcome{Result: trunks.ResultOK, SIPStatus: 200, RTT: 40 * time.Millisecond})
	obs(k, trunks.KindOptions, trunks.Outcome{Result: trunks.ResultTimeout})
	obs(k, trunks.KindRegister, trunks.Outcome{Result: trunks.ResultRejected, SIPStatus: 403})
	ct := map[string]string{"consumer": "acme", "trunk": "t1"}
	expect(t, m, "sip_trunk_probes_total", map[string]string{"consumer": "acme", "trunk": "t1", "result": "ok"}, 1)
	expect(t, m, "sip_trunk_probes_total", map[string]string{"consumer": "acme", "trunk": "t1", "result": "timeout"}, 1)
	expect(t, m, "sip_trunk_probe_seconds", ct, 1)
	if _, ok := value(t, m, "sip_trunk_probes_total", map[string]string{"result": "rejected"}); ok {
		t.Error("a REGISTER probe counted as an OPTIONS probe")
	}
	if s := histogramSum(t, m, "sip_trunk_probe_seconds", ct); s != 0.04 {
		t.Errorf("rtt sum %v, want 0.04", s)
	}
}

func TestLimitRefusal(t *testing.T) {
	m := newMetrics(t)
	tests := []struct {
		err  error
		want bool
	}{
		{&limits.QuotaError{Limit: limits.LimitConsumerCPS}, true},
		{fmt.Errorf("wrapped: %w", &limits.CapacityError{Limit: limits.LimitGlobalChannels}), true},
		{errors.New("other"), false},
		{nil, false},
	}
	for _, tt := range tests {
		if got := LimitRefusal(m, "acme", tt.err); got != tt.want {
			t.Errorf("%v: %v", tt.err, got)
		}
	}
	expect(t, m, "sip_limit_refusals_total", map[string]string{"limit": "consumer_cps"}, 1)
	expect(t, m, "sip_limit_refusals_total", map[string]string{"limit": "global_channels"}, 1)
}

func TestRTPReporterDeltas(t *testing.T) {
	m := newMetrics(t)
	r := NewRTPReporter(m, "acme", "t1")
	r.Report(rtp.Stats{PacketsIn: 100, PacketsOut: 90, Lost: 2, Jitter: 4 * time.Millisecond, ForeignDrops: 1, Underruns: 1})
	r.Report(rtp.Stats{PacketsIn: 150, PacketsOut: 140, Lost: 5, Jitter: 6 * time.Millisecond, ForeignDrops: 1, DTMFForeignSSRCDrops: 1, InvalidDrops: 2, Underruns: 3})
	r.Report(rtp.Stats{PacketsIn: 150, PacketsOut: 150, Lost: 0, ForeignDrops: 1, InvalidDrops: 2, Underruns: 3}) // source changed: Lost restarts
	r.Report(rtp.Stats{PacketsIn: 160, PacketsOut: 160, Lost: 1, Jitter: time.Millisecond, ForeignDrops: 1, InvalidDrops: 2, Underruns: 3})
	c := map[string]string{"consumer": "acme"}
	ct := map[string]string{"consumer": "acme", "trunk": "t1"}
	expect(t, m, "sip_rtp_packets_received_total", ct, 160)
	expect(t, m, "sip_rtp_packets_sent_total", ct, 160)
	expect(t, m, "sip_rtp_packets_lost_total", ct, 6)
	expect(t, m, "sip_rtp_foreign_drops_total", c, 1)
	expect(t, m, "sip_rtp_dtmf_foreign_ssrc_drops_total", c, 1)
	expect(t, m, "sip_rtp_invalid_drops_total", c, 2)
	expect(t, m, "sip_rtp_underruns_total", c, 3)
	expect(t, m, "sip_rtp_jitter_seconds", ct, 3) // no sample when nothing was received
	if got := r.MaxJitter(); got != 6*time.Millisecond {
		t.Errorf("MaxJitter %v, want the largest sample, 6ms", got)
	}
	if got := NewRTPReporter(m, "acme", "t1").MaxJitter(); got != 0 {
		t.Errorf("MaxJitter with no sample %v", got)
	}
}

type fakeLister []trunks.Trunk

func (f fakeLister) All() []trunks.Trunk { return f }

type fakeDIDs map[core.ConsumerID]int

func (f fakeDIDs) CountByConsumer() map[core.ConsumerID]int { return f }

// The inventory hook mirrors the registry at scrape time: registration states map to
// 0/1/2, disabled registration has no series, and consumers without trunks report 0.
func TestInventory(t *testing.T) {
	m := newMetrics(t)
	ts := fakeLister{
		{Consumer: "acme", ID: "a", State: trunks.StateUp, Registration: trunks.RegistrationView{State: trunks.RegistrationRegistered}},
		{Consumer: "acme", ID: "b", State: trunks.StateDown, Registration: trunks.RegistrationView{State: trunks.RegistrationFailed}},
		{Consumer: "acme", ID: "c", State: trunks.StateUnknown, Registration: trunks.RegistrationView{State: trunks.RegistrationRegistering}},
		{Consumer: "acme", ID: "d", State: trunks.StateUnknown, Registration: trunks.RegistrationView{State: trunks.RegistrationDisabled}},
	}
	Inventory(m, []core.ConsumerID{"acme", "idle"}, ts, fakeDIDs{"acme": 4})
	expect(t, m, "sip_registration_state", map[string]string{"trunk": "a"}, 2)
	expect(t, m, "sip_registration_state", map[string]string{"trunk": "b"}, 0)
	expect(t, m, "sip_registration_state", map[string]string{"trunk": "c"}, 1)
	expect(t, m, "sip_trunks", map[string]string{"consumer": "acme", "state": "unknown"}, 2)
	expect(t, m, "sip_trunks", map[string]string{"consumer": "acme", "state": "up"}, 1)
	expect(t, m, "sip_trunks", map[string]string{"consumer": "idle", "state": "up"}, 0)
	expect(t, m, "sip_dids", map[string]string{"consumer": "acme"}, 4)
	expect(t, m, "sip_dids", map[string]string{"consumer": "idle"}, 0)
	mfs, err := m.Gatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range mfs {
		if f.GetName() != "sip_registration_state" {
			continue
		}
		if n := len(f.GetMetric()); n != 3 {
			t.Errorf("%d registration series, want 3 (none for disabled)", n)
		}
	}
}

func TestNilMetrics(t *testing.T) {
	var m *telemetry.Metrics
	Callbacks(m).Delivered(callbacks.Delivery{})
	WSHooks(m, "a").OnDropped(1)
	MediaHooks(m, "a").OnPlayoutDrop(1)
	SIPDrop(m)(netip.Addr{}, sip.TCP, "banned")
	TrunkStateChange(m)(core.TrunkKey{}, trunks.StateChange{})
	Inventory(m, nil, fakeLister{}, fakeDIDs{})
	TrunkProbe(m)(core.TrunkKey{}, trunks.KindOptions, trunks.Outcome{Result: trunks.ResultOK})
	NewRTPReporter(m, "a", "t").Report(rtp.Stats{PacketsIn: 1})
}
