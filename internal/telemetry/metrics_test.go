package telemetry

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

// touchAll records one sample on every metric.
func touchAll(m *Metrics) {
	m.CallsActive("acme", DirectionOutbound, 1)
	m.Invite("acme", DirectionOutbound, "t1", "answered")
	m.FinalResponse("acme", DirectionOutbound, "t1", 200)
	m.CodecReject("acme", DirectionInbound)
	m.OfferTimeout("acme")
	m.TrunkUp("acme", "t1", true)
	m.RegisterFailure("acme", "t1", "timeout")
	m.RTPPackets("acme", "t1", 10, 9)
	m.RTPLost("acme", "t1", 2)
	m.RTPJitter("acme", "t1", 0.004)
	m.RTPForeignDrops("acme", 1)
	m.RTPDTMFForeignSSRCDrops("acme", 1)
	m.HTTPConnectionRefused(HTTPServerControl, HTTPRefusedPerIP)
	m.RTPInvalidDrops("acme", 1)
	m.RTPUnderruns("acme", 3)
	m.MediaWSDropped("acme", DirectionToConsumer, 4)
	m.MediaWSInvalid("acme", "malformed_json")
	m.MediaWSReconnect("acme", ReconnectOK)
	m.RecordingUpload("acme")
	m.RecordingUploadFailure("acme")
	m.RecordingGiveUp("acme")
	m.RecordingTruncated("acme")
	m.RecordingSpool(ConsumerNone, 2, 2048)
	m.UnknownSourceDrop("unknown_source", "udp")
	m.SIPParseError()
	m.CallbackDelivered("acme", "answer", 0.2)
	m.CallbackRetried("acme", "answer", "http_5xx")
	m.CallbackDropped("acme", "hangup", "retries_exhausted")
	m.ControlRequest("acme", "POST /v1/calls", "POST", 201, 0.03)
	m.ControlAuthFailure(ConsumerUnknown, "bad_token")
	m.IdempotencyHit("acme", "replayed")
	m.LimitRefusal("acme", "consumer_cps")
	m.DIDPut("acme", "owned_by_other")
	m.Draining(true)
	m.CallEnded("acme", DirectionOutbound, "completed", "")
	m.SetInventory(Inventory{Consumers: []string{"acme"},
		Trunks: []TrunkInventory{{Consumer: "acme", ID: "t1", State: "up", Registration: RegistrationRegistered, HasRegistration: true}},
		DIDs:   map[string]int{"acme": 2}})
	m.BuildInfo("1.2.3")
	m.Panic("acme", "rtp")
	touchCall(m)
}

// touchCall records one sample on every metric of record_call.go, and sets the
// gauges whose recording sites come later (process gauges, OTLP queue).
func touchCall(m *Metrics) {
	ctx := context.Background()
	m.PostDialDelay(ctx, "acme", "t1", 2*time.Second)
	m.AnswerDelay(ctx, "acme", DirectionOutbound, "t1", 5*time.Second)
	m.SetupToFirstAudio(ctx, "acme", DirectionOutbound, "t1", 5500*time.Millisecond)
	m.MediaWSConnect(ctx, "acme", true, 30*time.Millisecond)
	m.CallMedia(ctx, "acme", DirectionOutbound, "t1", CallMediaSummary{Expected: 1000, Lost: 10, MaxJitter: 15 * time.Millisecond, WSLosses: 1})
	m.CallbackAttempt(ctx, "acme", "answer", true, 80*time.Millisecond)
	m.CallbackSettled("acme", "answer", true, 1)
	m.InboundOffer(ctx, "acme", OfferAnswered, 300*time.Millisecond)
	m.RecordingUploadAttempt(ctx, "acme", true, 2*time.Second)
	m.RecordingSize("acme", 3<<20)
	m.TrunkProbe("acme", "t1", ProbeOK, 40*time.Millisecond)
	m.SetChannelLimits(ChannelLimits{Global: 100, Consumers: []ConsumerChannelLimit{{Consumer: "acme", Reserved: 10, Max: 50}}})
	m.ObserveProcess()
	m.ObserveExport(fakeExportStats)
}

// fakeExportStats is an export-health source with every signal and reason.
func fakeExportStats() []SignalStats {
	reasons := func(keys ...string) map[string]uint64 {
		out := map[string]uint64{}
		for i, k := range keys {
			out[k] = uint64(i)
		}
		return out
	}
	var out []SignalStats
	for _, sig := range []string{SignalTraces, SignalLogs, SignalMetrics} {
		s := SignalStats{
			Signal: sig, Exported: 42,
			Dropped:  reasons(DropQueueFull, DropExportFailed, DropShutdown),
			Failures: reasons(FailureTimeout, FailureRejected, FailureUnavailable, FailureOther),
			Queued:   3,
		}
		if sig == SignalMetrics {
			s.Queued = -1
		}
		out = append(out, s)
	}
	return out
}

func newMetrics(t *testing.T, opts Options) *Metrics {
	t.Helper()
	m, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Shutdown(context.Background()) })
	return m
}

func scrape(t *testing.T, m *Metrics) map[string]*dto.MetricFamily {
	t.Helper()
	srv := httptest.NewServer(m.Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/metrics") //nolint:noctx // test
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	p := expfmt.NewTextParser(model.UTF8Validation)
	fams, err := p.TextToMetricFamilies(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return fams
}

var promType = map[Kind]dto.MetricType{
	Counter:   dto.MetricType_COUNTER,
	UpDown:    dto.MetricType_GAUGE,
	Gauge:     dto.MetricType_GAUGE,
	Histogram: dto.MetricType_HISTOGRAM,

	ObservedCounter: dto.MetricType_COUNTER,
}

func labelNames(mt *dto.Metric) []string {
	var out []string
	for _, l := range mt.GetLabel() {
		out = append(out, l.GetName())
	}
	sort.Strings(out)
	return out
}

func TestScrapeMatchesTable(t *testing.T) {
	m := newMetrics(t, Options{RuntimeMetrics: true})
	touchAll(m)
	fams := scrape(t, m)
	for _, d := range Definitions() {
		f, ok := fams[d.Name]
		if !ok {
			t.Errorf("%s: not exposed", d.Name)
			continue
		}
		if f.GetType() != promType[d.Kind] {
			t.Errorf("%s: type %v, want %v", d.Name, f.GetType(), promType[d.Kind])
		}
		if f.GetHelp() != d.Help {
			t.Errorf("%s: help %q", d.Name, f.GetHelp())
		}
		want := slices.Clone(d.Labels)
		sort.Strings(want)
		for _, mt := range f.GetMetric() {
			if got := labelNames(mt); !slices.Equal(got, want) {
				t.Errorf("%s: labels %v, want %v", d.Name, got, want)
			}
		}
		if d.Kind == Histogram {
			got := f.GetMetric()[0].GetHistogram().GetBucket()
			var bounds []float64
			for _, b := range got {
				if math.IsInf(b.GetUpperBound(), 1) {
					continue // the text format always lists +Inf
				}
				bounds = append(bounds, b.GetUpperBound())
			}
			if !slices.Equal(bounds, d.Buckets) {
				t.Errorf("%s: buckets %v, want %v", d.Name, bounds, d.Buckets)
			}
		}
	}
	// Every exposed sip_ family is in the table; nothing else leaks in.
	for name := range fams {
		switch {
		case strings.HasPrefix(name, "go_"), strings.HasPrefix(name, "process_"), strings.HasPrefix(name, "promhttp_"):
		case slices.ContainsFunc(Definitions(), func(d Def) bool { return d.Name == name }):
		default:
			t.Errorf("exposed metric %s is not in the table", name)
		}
	}
	if _, ok := fams["go_goroutines"]; !ok {
		t.Error("runtime metrics missing")
	}
}

func sample(t *testing.T, fams map[string]*dto.MetricFamily, name string, labels map[string]string) (float64, bool) {
	t.Helper()
	f, ok := fams[name]
	if !ok {
		return 0, false
	}
next:
	for _, mt := range f.GetMetric() {
		for _, l := range mt.GetLabel() {
			if want, ok := labels[l.GetName()]; ok && want != l.GetValue() {
				continue next
			}
		}
		switch {
		case mt.GetCounter() != nil:
			return mt.GetCounter().GetValue(), true
		case mt.GetGauge() != nil:
			return mt.GetGauge().GetValue(), true
		case mt.GetHistogram() != nil:
			return float64(mt.GetHistogram().GetSampleCount()), true
		}
	}
	return 0, false
}

func TestValues(t *testing.T) {
	m := newMetrics(t, Options{})
	tests := []struct {
		name   string
		do     func()
		metric string
		labels map[string]string
		want   float64
	}{
		{"calls active up and down", func() {
			m.CallsActive("a", DirectionInbound, 1)
			m.CallsActive("a", DirectionInbound, 1)
			m.CallsActive("a", DirectionInbound, -1)
		}, "sip_calls_active", map[string]string{"consumer": "a", "direction": "inbound"}, 1},
		{"code folded", func() { m.FinalResponse("a", DirectionOutbound, "t", 9999) }, "sip_final_responses_total",
			map[string]string{"code": "other"}, 1},
		{"code kept", func() { m.FinalResponse("a", DirectionInbound, "t", 486) }, "sip_final_responses_total",
			map[string]string{"code": "486", "direction": "inbound", "trunk": "t"}, 1},
		{"empty trunk is none", func() { m.Invite("a", DirectionInbound, "", "no_trunk") }, "sip_invites_total",
			map[string]string{"trunk": "none", "result": "no_trunk"}, 1},
		{"call ended without reason", func() { m.CallEnded("a", DirectionInbound, "completed", "") }, "sip_calls_ended_total",
			map[string]string{"direction": "inbound", "status": "completed", "reason": "none"}, 1},
		{"call ended with reason", func() { m.CallEnded("a", DirectionOutbound, "failed", "media_timeout") }, "sip_calls_ended_total",
			map[string]string{"status": "failed", "reason": "media_timeout"}, 1},
		{"trunk down refusal", func() { m.LimitRefusal("a", LimitTrunkDown) }, "sip_limit_refusals_total",
			map[string]string{"limit": "trunk_down"}, 1},
		{"empty consumer is unknown", func() { m.OfferTimeout("") }, "sip_inbound_offer_timeouts_total",
			map[string]string{"consumer": "unknown"}, 1},
		{"source drop has consumer none", func() { m.UnknownSourceDrop("banned", "tcp") }, "sip_unknown_source_drops_total",
			map[string]string{"consumer": "none", "transport": "tcp", "reason": "banned"}, 1},
		{"parse error has consumer none", func() { m.SIPParseError(); m.SIPParseError() }, "sip_parse_errors_total",
			map[string]string{"consumer": "none"}, 2},
		{"zero and negative counts ignored", func() { m.RTPLost("z", "t", 0); m.RTPLost("z", "t", -3); m.RTPLost("z", "t", 5) },
			"sip_rtp_packets_lost_total", map[string]string{"consumer": "z", "trunk": "t"}, 5},
		{"trunk down", func() { m.TrunkUp("a", "t2", true); m.TrunkUp("a", "t2", false) }, "sip_trunk_up",
			map[string]string{"trunk": "t2"}, 0},
		{"drain defaults to serving", func() {}, "sip_drain_state", map[string]string{"consumer": "none"}, 0},
		{"histogram count", func() { m.RTPJitter("h", "t", 0.01); m.RTPJitter("h", "t", 0.02); m.RTPJitter("h", "t", -1) },
			"sip_rtp_jitter_seconds", map[string]string{"consumer": "h", "trunk": "t"}, 2},
		{"spool gauge", func() { m.RecordingSpool(ConsumerNone, 3, 10) }, "sip_recording_spool_bytes",
			map[string]string{"consumer": "none"}, 10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.do()
			got, ok := sample(t, scrape(t, m), tt.metric, tt.labels)
			if !ok || got != tt.want {
				t.Fatalf("%s%v = %v (found %v), want %v", tt.metric, tt.labels, got, ok, tt.want)
			}
		})
	}
}

func TestBuildInfo(t *testing.T) {
	m := newMetrics(t, Options{})
	m.BuildInfo("1.0.0")
	m.BuildInfo("1.0.1")
	f := scrape(t, m)["gossip_build_info"]
	if f == nil || len(f.GetMetric()) != 1 {
		t.Fatalf("gossip_build_info: %v", f)
	}
	if v, ok := sample(t, scrape(t, m), "gossip_build_info", map[string]string{"version": "1.0.1", "go_version": runtime.Version()}); !ok || v != 1 {
		t.Fatalf("gossip_build_info = %v (found %v)", v, ok)
	}
}

// SetInventory replaces every series: consumers without trunks report zeros, deleted
// trunks disappear, and trunks without registration have no registration series.
func TestInventory(t *testing.T) {
	m := newMetrics(t, Options{})
	n := 0
	m.OnCollect(func() {
		n++
		inv := Inventory{Consumers: []string{"a", "b"}, DIDs: map[string]int{"a": 3},
			Trunks: []TrunkInventory{
				{Consumer: "a", ID: "t1", State: "up", Registration: RegistrationRegistered, HasRegistration: true},
				{Consumer: "a", ID: "t2", State: "down", Registration: RegistrationFailed, HasRegistration: true},
				{Consumer: "a", ID: "t3", State: "unknown"},
			}}
		if n > 1 { // second scrape: t2 deleted
			inv.Trunks = inv.Trunks[:1]
		}
		m.SetInventory(inv)
	})
	fams := scrape(t, m)
	for _, c := range []struct {
		name   string
		labels map[string]string
		want   float64
	}{
		{"sip_trunks", map[string]string{"consumer": "a", "state": "up"}, 1},
		{"sip_trunks", map[string]string{"consumer": "a", "state": "down"}, 1},
		{"sip_trunks", map[string]string{"consumer": "a", "state": "unknown"}, 1},
		{"sip_trunks", map[string]string{"consumer": "b", "state": "up"}, 0},
		{"sip_dids", map[string]string{"consumer": "a"}, 3},
		{"sip_dids", map[string]string{"consumer": "b"}, 0},
		{"sip_registration_state", map[string]string{"trunk": "t1"}, 2},
		{"sip_registration_state", map[string]string{"trunk": "t2"}, 0},
	} {
		if v, ok := sample(t, fams, c.name, c.labels); !ok || v != c.want {
			t.Errorf("%s%v = %v (found %v), want %v", c.name, c.labels, v, ok, c.want)
		}
	}
	if _, ok := sample(t, fams, "sip_registration_state", map[string]string{"trunk": "t3"}); ok {
		t.Error("trunk without registration has a registration series")
	}
	fams = scrape(t, m)
	if _, ok := sample(t, fams, "sip_registration_state", map[string]string{"trunk": "t2"}); ok {
		t.Error("deleted trunk still has a registration series")
	}
	if v, _ := sample(t, fams, "sip_trunks", map[string]string{"consumer": "a", "state": "down"}); v != 0 {
		t.Errorf("sip_trunks{a,down} = %v after delete, want 0", v)
	}
}

func TestTrunkForgetRemovesSeries(t *testing.T) {
	m := newMetrics(t, Options{})
	m.TrunkUp("a", "t1", true)
	m.TrunkUp("a", "t2", true)
	if _, ok := sample(t, scrape(t, m), "sip_trunk_up", map[string]string{"trunk": "t1"}); !ok {
		t.Fatal("t1 missing")
	}
	m.TrunkForget("a", "t1")
	fams := scrape(t, m)
	if _, ok := sample(t, fams, "sip_trunk_up", map[string]string{"trunk": "t1"}); ok {
		t.Fatal("t1 still exposed after forget")
	}
	if _, ok := sample(t, fams, "sip_trunk_up", map[string]string{"trunk": "t2"}); !ok {
		t.Fatal("t2 lost")
	}
}

func TestNilMetricsIsNoop(t *testing.T) {
	var m *Metrics
	touchAll(m)
	m.TrunkForget("a", "b")
	if err := m.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(m.Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/healthz") //nolint:noctx // test
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz %d", resp.StatusCode)
	}
}

func TestHandlerRoutes(t *testing.T) {
	m := newMetrics(t, Options{})
	h := m.Handler()
	tests := []struct {
		method, path string
		code         int
		body         string
	}{
		{http.MethodGet, "/healthz", 200, "ok\n"},
		{http.MethodGet, "/metrics", 200, "sip_drain_state"},
		{http.MethodPost, "/metrics", 405, ""},
		{http.MethodGet, "/other", 404, ""},
	}
	for _, tt := range tests {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(tt.method, tt.path, nil))
		body, _ := io.ReadAll(rec.Body)
		if rec.Code != tt.code || !strings.Contains(string(body), tt.body) {
			t.Errorf("%s %s: %d %q", tt.method, tt.path, rec.Code, body)
		}
	}
}

func TestConcurrentRecording(t *testing.T) {
	m := newMetrics(t, Options{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				touchAll(m)
				m.TrunkForget("acme", "t1")
			}
		}()
	}
	srv := httptest.NewServer(m.Handler())
	defer srv.Close()
	for range 5 {
		resp, err := http.Get(srv.URL + "/metrics") //nolint:noctx // test
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	wg.Wait()
	got, _ := sample(t, scrape(t, m), "sip_invites_total", map[string]string{"consumer": "acme"})
	if got != 800 {
		t.Fatalf("invites = %v, want 800", got)
	}
}

func TestShutdownStopsRecording(t *testing.T) {
	m, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	touchAll(m) // must not panic
}

// histogram returns the count and sum of the first series of name matching labels.
func histogram(fams map[string]*dto.MetricFamily, name string, labels map[string]string) (count uint64, sum float64, ok bool) {
	f, found := fams[name]
	if !found {
		return 0, 0, false
	}
next:
	for _, mt := range f.GetMetric() {
		for _, l := range mt.GetLabel() {
			if want, ok := labels[l.GetName()]; ok && want != l.GetValue() {
				continue next
			}
		}
		if h := mt.GetHistogram(); h != nil {
			return h.GetSampleCount(), h.GetSampleSum(), true
		}
	}
	return 0, 0, false
}

func TestCallMetrics(t *testing.T) {
	ctx := context.Background()
	type want struct {
		metric string
		labels map[string]string
		count  uint64
		sum    float64
	}
	tests := []struct {
		name string
		do   func(m *Metrics)
		want []want
		// absent lists metrics that must have no series.
		absent []string
	}{
		{"post-dial delay", func(m *Metrics) {
			m.PostDialDelay(ctx, "a", "t1", 1500*time.Millisecond)
			m.PostDialDelay(ctx, "a", "t1", -time.Second)
		}, []want{{"sip_post_dial_delay_seconds", map[string]string{"consumer": "a", "trunk": "t1"}, 1, 1.5}}, nil},
		{"answer delay, empty trunk is none", func(m *Metrics) {
			m.AnswerDelay(ctx, "a", DirectionInbound, "", 3*time.Second)
		}, []want{{"sip_answer_delay_seconds", map[string]string{"direction": "inbound", "trunk": "none"}, 1, 3}}, nil},
		{"setup to first audio", func(m *Metrics) {
			m.SetupToFirstAudio(ctx, "a", DirectionOutbound, "t1", 4*time.Second)
			m.SetupToFirstAudio(ctx, "a", DirectionOutbound, "t1", -1)
		}, []want{{"sip_setup_to_first_audio_seconds", map[string]string{"direction": "outbound", "trunk": "t1"}, 1, 4}}, nil},
		{"media socket connect", func(m *Metrics) {
			m.MediaWSConnect(ctx, "a", true, 20*time.Millisecond)
			m.MediaWSConnect(ctx, "a", false, time.Second)
			m.MediaWSConnect(nil, "a", false, time.Second) //nolint:staticcheck // nil ctx is tolerated
		}, []want{
			{"sip_media_ws_connect_seconds", map[string]string{"result": "ok"}, 1, 0.02},
			{"sip_media_ws_connect_seconds", map[string]string{"result": "failed"}, 2, 2},
		}, nil},
		{"call media summary", func(m *Metrics) {
			m.CallMedia(ctx, "a", DirectionOutbound, "t1", CallMediaSummary{Expected: 200, Lost: 4, MaxJitter: 30 * time.Millisecond, WSLosses: 2})
		}, []want{
			{"sip_call_rtp_loss_ratio", map[string]string{"direction": "outbound", "trunk": "t1"}, 1, 0.02},
			{"sip_call_rtp_max_jitter_seconds", map[string]string{"trunk": "t1"}, 1, 0.03},
			{"sip_call_media_ws_losses", map[string]string{"direction": "outbound"}, 1, 2},
		}, nil},
		{"loss only from 50 expected, jitter only with a sample", func(m *Metrics) {
			m.CallMedia(ctx, "a", DirectionInbound, "t1", CallMediaSummary{Expected: 49, Lost: 49})
		}, []want{{"sip_call_media_ws_losses", map[string]string{"direction": "inbound"}, 1, 0}},
			[]string{"sip_call_rtp_loss_ratio", "sip_call_rtp_max_jitter_seconds"}},
		{"loss at exactly 50, negative loss is 0", func(m *Metrics) {
			m.CallMedia(ctx, "a", DirectionInbound, "t1", CallMediaSummary{Expected: 50, Lost: 5})
			m.CallMedia(ctx, "a", DirectionInbound, "t1", CallMediaSummary{Expected: 100, Lost: -3})
		}, []want{{"sip_call_rtp_loss_ratio", map[string]string{"direction": "inbound"}, 2, 0.1}}, nil},
		{"callback attempt and settled", func(m *Metrics) {
			m.CallbackAttempt(ctx, "a", "answer", false, 2*time.Second)
			m.CallbackAttempt(ctx, "a", "answer", true, 100*time.Millisecond)
			m.CallbackSettled("a", "answer", true, 2)
			m.CallbackSettled("a", "hangup", false, 8)
		}, []want{
			{"sip_callback_attempt_seconds", map[string]string{"event": "answer", "result": "failed"}, 1, 2},
			{"sip_callback_attempt_seconds", map[string]string{"event": "answer", "result": "ok"}, 1, 0.1},
			{"sip_callback_attempts", map[string]string{"event": "answer", "outcome": "delivered"}, 1, 2},
			{"sip_callback_attempts", map[string]string{"event": "hangup", "outcome": "dropped"}, 1, 8},
		}, nil},
		{"inbound offer", func(m *Metrics) {
			m.InboundOffer(ctx, "a", OfferTimeout, 4*time.Second)
			m.InboundOffer(ctx, "a", OfferAnswered, 250*time.Millisecond)
		}, []want{
			{"sip_inbound_offer_seconds", map[string]string{"outcome": "timeout"}, 1, 4},
			{"sip_inbound_offer_seconds", map[string]string{"outcome": "answered"}, 1, 0.25},
		}, nil},
		{"recording upload and size", func(m *Metrics) {
			m.RecordingUploadAttempt(ctx, "a", false, 10*time.Second)
			m.RecordingUploadAttempt(ctx, "a", true, time.Second)
			m.RecordingSize("a", 1<<20)
			m.RecordingSize("a", -1)
		}, []want{
			{"sip_recording_upload_seconds", map[string]string{"result": "failed"}, 1, 10},
			{"sip_recording_upload_seconds", map[string]string{"result": "ok"}, 1, 1},
			{"sip_recording_size_bytes", map[string]string{"consumer": "a"}, 1, 1 << 20},
		}, nil},
		{"trunk probe round trip only when ok", func(m *Metrics) {
			m.TrunkProbe("a", "t1", ProbeOK, 50*time.Millisecond)
			m.TrunkProbe("a", "t1", probeTimeout, 5*time.Second)
		}, []want{{"sip_trunk_probe_seconds", map[string]string{"trunk": "t1"}, 1, 0.05}}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newMetrics(t, Options{})
			tt.do(m)
			fams := scrape(t, m)
			for _, w := range tt.want {
				count, sum, ok := histogram(fams, w.metric, w.labels)
				if !ok || count != w.count || math.Abs(sum-w.sum) > 1e-9 {
					t.Errorf("%s%v = count %d sum %v (found %v), want %d %v", w.metric, w.labels, count, sum, ok, w.count, w.sum)
				}
			}
			for _, name := range tt.absent {
				if _, ok := fams[name]; ok {
					t.Errorf("%s recorded", name)
				}
			}
		})
	}
}

func TestTrunkProbeCounts(t *testing.T) {
	m := newMetrics(t, Options{})
	for _, r := range []string{ProbeOK, ProbeOK, probeTimeout, probeRejected, probeError} {
		m.TrunkProbe("a", "t1", r, 10*time.Millisecond)
	}
	fams := scrape(t, m)
	for r, want := range map[string]float64{ProbeOK: 2, probeTimeout: 1, probeRejected: 1, probeError: 1} {
		if v, ok := sample(t, fams, "sip_trunk_probes_total", map[string]string{"consumer": "a", "trunk": "t1", "result": r}); !ok || v != want {
			t.Errorf("sip_trunk_probes_total{result=%s} = %v (found %v), want %v", r, v, ok, want)
		}
	}
}

func TestChannelLimits(t *testing.T) {
	m := newMetrics(t, Options{})
	m.SetChannelLimits(ChannelLimits{Global: 200, Consumers: []ConsumerChannelLimit{
		{Consumer: "a", Reserved: 10, Max: 50}, {Consumer: "b", Reserved: 0, Max: 20}}})
	m.SetChannelLimits(ChannelLimits{Global: 100, Consumers: []ConsumerChannelLimit{{Consumer: "a", Reserved: 5, Max: 40}}})
	fams := scrape(t, m)
	for _, c := range []struct {
		consumer, limit string
		want            float64
	}{{"none", "global", 100}, {"a", "reserved", 5}, {"a", "max", 40}} {
		if v, ok := sample(t, fams, "sip_channel_limit", map[string]string{"consumer": c.consumer, "limit": c.limit}); !ok || v != c.want {
			t.Errorf("sip_channel_limit{%s,%s} = %v (found %v), want %v", c.consumer, c.limit, v, ok, c.want)
		}
	}
	if _, ok := sample(t, fams, "sip_channel_limit", map[string]string{"consumer": "b"}); ok {
		t.Error("a consumer removed from the limits keeps its series")
	}
	if n := len(fams["sip_channel_limit"].GetMetric()); n != 3 {
		t.Errorf("%d sip_channel_limit series, want 3", n)
	}
}

// The Prometheus page names, types and labels of the metrics that existed before the
// OpenTelemetry work are a contract with dashboards and alert rules: they never change.
func TestExistingMetricsUnchanged(t *testing.T) {
	existing := map[string]string{ // name → type and labels
		"sip_calls_active":                    "gauge consumer,direction",
		"sip_invites_total":                   "counter consumer,direction,trunk,result",
		"sip_final_responses_total":           "counter consumer,direction,trunk,code",
		"sip_codec_rejections_total":          "counter consumer,direction",
		"sip_inbound_offer_timeouts_total":    "counter consumer",
		"sip_trunk_up":                        "gauge consumer,trunk",
		"sip_register_failures_total":         "counter consumer,trunk,reason",
		"sip_rtp_packets_received_total":      "counter consumer,trunk",
		"sip_rtp_packets_sent_total":          "counter consumer,trunk",
		"sip_rtp_packets_lost_total":          "counter consumer,trunk",
		"sip_rtp_jitter_seconds":              "histogram consumer,trunk",
		"sip_rtp_foreign_drops_total":         "counter consumer",
		"sip_rtp_invalid_drops_total":         "counter consumer",
		"sip_rtp_underruns_total":             "counter consumer",
		"sip_media_ws_dropped_frames_total":   "counter consumer,direction",
		"sip_media_ws_invalid_frames_total":   "counter consumer,reason",
		"sip_media_ws_reconnects_total":       "counter consumer,result",
		"sip_recording_uploads_total":         "counter consumer",
		"sip_recording_upload_failures_total": "counter consumer",
		"sip_recording_give_ups_total":        "counter consumer",
		"sip_recording_truncated_total":       "counter consumer",
		"sip_recording_spool_files":           "gauge consumer",
		"sip_recording_spool_bytes":           "gauge consumer",
		"sip_unknown_source_drops_total":      "counter consumer,transport,reason",
		"sip_callbacks_delivered_total":       "counter consumer,event",
		"sip_callback_delivery_seconds":       "histogram consumer,event",
		"sip_callbacks_retried_total":         "counter consumer,event,reason",
		"sip_callbacks_dropped_total":         "counter consumer,event,reason",
		"sip_control_requests_total":          "counter consumer,route,method,code",
		"sip_control_request_seconds":         "histogram consumer,route,method",
		"sip_control_auth_failures_total":     "counter consumer,reason",
		"sip_control_idempotency_hits_total":  "counter consumer,outcome",
		"sip_limit_refusals_total":            "counter consumer,limit",
		"sip_did_puts_total":                  "counter consumer,result",
		"sip_drain_state":                     "gauge consumer",
		"sip_calls_ended_total":               "counter consumer,direction,status,reason",
		"sip_registration_state":              "gauge consumer,trunk",
		"sip_trunks":                          "gauge consumer,state",
		"sip_dids":                            "gauge consumer",
		"gossip_build_info":                   "gauge version,go_version",
		"sip_panics_total":                    "counter consumer,component",
	}
	if len(existing) != 41 {
		t.Fatalf("%d existing metrics listed, want 41", len(existing))
	}
	defs := Definitions()
	for name, want := range existing {
		i := slices.IndexFunc(defs, func(d Def) bool { return d.Name == name })
		if i < 0 {
			t.Errorf("%s: gone from the table", name)
			continue
		}
		if got := defs[i].Kind.String() + " " + strings.Join(defs[i].Labels, ","); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	m := newMetrics(t, Options{})
	touchAll(m)
	fams := scrape(t, m)
	for name := range existing {
		if _, ok := fams[name]; !ok {
			t.Errorf("%s: not on the Prometheus page", name)
		}
	}
}

// Trunk probe failure results, as the trunks package reports them.
const (
	probeTimeout  = "timeout"
	probeRejected = "rejected"
	probeError    = "error"
)
