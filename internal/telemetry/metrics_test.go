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
