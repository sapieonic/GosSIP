package session

import (
	"log/slog"
	"math"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/rtp"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/telemetry"
)

// histCount returns the sample count and sum of every series of a histogram whose labels
// include want.
func histCount(t *testing.T, m *telemetry.Metrics, name string, want map[string]string) (n uint64, sum float64) {
	t.Helper()
	mfs, err := m.Gatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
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
			n += s.GetHistogram().GetSampleCount()
			sum += s.GetHistogram().GetSampleSum()
		}
	}
	return n, sum
}

// statsStream reports fixed final RTP counters.
type statsStream struct {
	*fakeStream
	st rtp.Stats
}

func (s statsStream) Stats() rtp.Stats { return s.st }

type statsAlloc struct {
	*fakeAlloc
	st rtp.Stats
}

func (a statsAlloc) Allocate() (MediaStream, error) {
	s, err := a.fakeAlloc.Allocate()
	if err != nil {
		return nil, err
	}
	return statsStream{fakeStream: s.(*fakeStream), st: a.st}, nil
}

// TestCallSetupAndMediaMetrics: an answered outbound call records post-dial delay, answer
// delay, setup to first audio, the media socket connect time and, at its end, the media
// summary; the call ended line and histograms agree.
func TestCallSetupAndMediaMetrics(t *testing.T) {
	var mt *telemetry.Metrics
	r := newRig(t, withMetrics(t, &mt), func(_ *Config, d *Deps) {
		d.Streams = statsAlloc{fakeAlloc: d.Streams.(*fakeAlloc), st: rtp.Stats{PacketsIn: 990, PacketsOut: 1000, Lost: 10}}
	})
	id, d := r.connect(baseReq())
	r.clock.Advance(2 * time.Second)
	b := r.answer(d)
	r.clock.Advance(time.Second)
	b.cfg.OnFirstFrame(telemetry.DirectionToConsumer)
	d.push(dialog.RemoteBye{})
	r.waitEnded(id)

	out := map[string]string{"consumer": string(agency), "direction": string(core.DirectionOutbound), "trunk": trunkID}
	for name, want := range map[string]struct {
		labels map[string]string
		sum    float64
	}{
		"sip_post_dial_delay_seconds":      {map[string]string{"consumer": string(agency), "trunk": trunkID}, 0},
		"sip_answer_delay_seconds":         {out, 2},
		"sip_setup_to_first_audio_seconds": {out, 3},
		"sip_media_ws_connect_seconds":     {map[string]string{"consumer": string(agency), "result": "ok"}, 0},
		"sip_call_rtp_loss_ratio":          {out, 0.01},
		"sip_call_media_ws_losses":         {map[string]string{"consumer": string(agency), "direction": "outbound"}, 0},
	} {
		n, sum := histCount(t, mt, name, want.labels)
		if n != 1 || sum < want.sum-1e-9 || sum > want.sum+1e-9 {
			t.Errorf("%s: %d samples, sum %v; want 1, %v", name, n, sum, want.sum)
		}
	}
}

// TestUnansweredCallNoMediaSummary: a call that never connected records no media summary.
func TestUnansweredCallNoMediaSummary(t *testing.T) {
	var mt *telemetry.Metrics
	r := newRig(t, withMetrics(t, &mt))
	id, d := r.connect(baseReq())
	d.push(dialog.Failed{Code: 486})
	r.waitEnded(id)
	for _, name := range []string{"sip_call_media_ws_losses", "sip_call_rtp_loss_ratio", "sip_answer_delay_seconds"} {
		if n, _ := histCount(t, mt, name, nil); n != 0 {
			t.Errorf("%s: %d samples", name, n)
		}
	}
	if n, _ := histCount(t, mt, "sip_post_dial_delay_seconds", nil); n != 1 {
		t.Errorf("post-dial delay samples %d", n)
	}
}

// TestInboundOfferMetric: the offer's response time is recorded with its outcome.
func TestInboundOfferMetric(t *testing.T) {
	for _, tc := range []struct {
		name    string
		result  offerResult
		outcome string
	}{
		{"answered", offerResult{ans: callbacks.OfferAnswer{Action: callbacks.ActionReject, SIPStatus: 486}, stats: okStats()}, telemetry.OfferAnswered},
		{"timeout", offerResult{err: &callbacks.OfferError{Kind: callbacks.OfferTimeout}}, telemetry.OfferTimeout},
		{"refused", offerResult{err: &callbacks.OfferError{Kind: callbacks.OfferHTTPStatus, HTTPStatus: 500}}, telemetry.OfferRefused},
		{"invalid", offerResult{err: &callbacks.OfferError{Kind: callbacks.OfferInvalidAnswer}}, telemetry.OfferInvalid},
		{"error", offerResult{err: &callbacks.OfferError{Kind: callbacks.OfferTransport}}, telemetry.OfferError},
		{"stream_url not allowed", offerResult{ans: callbacks.OfferAnswer{Action: callbacks.ActionStream, StreamURL: "wss://elsewhere/x"}, stats: okStats()}, telemetry.OfferInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mt *telemetry.Metrics
			r := newInRig(t, withMetrics(t, &mt))
			_, oc := r.arrive(testDID(""))
			r.clock.Advance(300 * time.Millisecond)
			oc.reply <- tc.result
			id := oc.ev.CallID
			r.waitEnded(id)
			n, sum := histCount(t, mt, "sip_inbound_offer_seconds", map[string]string{"consumer": string(agency), "outcome": tc.outcome})
			if n != 1 || sum != 0.3 {
				t.Errorf("%d samples sum %v, want 1 of 0.3 s", n, sum)
			}
		})
	}
}

// endedLine captures the attributes of the rig's `call ended` line.
func endedLine(r *rig) func() map[string]slog.Value {
	var mu sync.Mutex
	var line map[string]slog.Value
	r.m.log = slog.New(attrCapture{f: func(msg string, attrs map[string]slog.Value) {
		if msg == "call ended" {
			mu.Lock()
			line = attrs
			mu.Unlock()
		}
	}})
	return func() map[string]slog.Value {
		mu.Lock()
		defer mu.Unlock()
		return line
	}
}

// TestPostDialDelayAndDurations: 100 Trying, then 183 after 1.2 s: post-dial delay is
// 1200 ms on the call ended line and the call span and 1.2 s in its histogram, and the 100
// is not counted as ringing. With the clock moving through ringing and talk, ring_ms (from
// creation to answer), talk_ms and answer_delay_ms are measured too.
func TestPostDialDelayAndDurations(t *testing.T) {
	var mt *telemetry.Metrics
	rec := tracetest.NewSpanRecorder()
	r := newRig(t, withMetrics(t, &mt), withTracing(rec))
	line := endedLine(r)
	d, out := r.startDial(baseReq())
	d.push(dialog.Provisional{Code: 100})
	o := waitOutcome(t, out)
	if o.err != nil {
		t.Fatal(o.err)
	}
	id := o.view.ID
	if o.view.State == core.StateRinging {
		t.Fatal("100 Trying counted as ringing")
	}
	if n, _ := histCount(t, mt, "sip_post_dial_delay_seconds", nil); n != 0 {
		t.Fatalf("post-dial delay recorded at 100 Trying (%d samples)", n)
	}
	r.clock.Advance(1200 * time.Millisecond)
	d.push(dialog.Provisional{Code: 183})
	eventually(t, "ringing", func() bool { v, _ := r.m.Get(agency, id); return v.State == core.StateRinging })
	r.clock.Advance(800 * time.Millisecond)
	b := r.answer(d)
	r.clock.Advance(5 * time.Second)
	b.cfg.OnFirstFrame(telemetry.DirectionToConsumer)
	d.push(dialog.RemoteBye{})
	v := r.waitEnded(id)

	want := map[string]int64{attrPDD: 1200, attrAnswerDelay: 2000, "ring_ms": 2000, "talk_ms": 5000, attrFirstAudio: 7000}
	l := line()
	ct := spansOf(t, rec, id, v, trace.SpanContext{})
	a := attrsOf(ct.call.Attributes())
	for k, w := range want {
		if got, ok := l[k]; !ok || got.Int64() != w {
			t.Errorf("call ended %s = %v (set %v), want %d", k, got, ok, w)
		}
		if got, ok := a[attribute.Key(k)]; !ok || got.AsInt64() != w {
			t.Errorf("call span %s = %v (set %v), want %d", k, got.AsInterface(), ok, w)
		}
	}
	for name, w := range map[string]float64{"sip_post_dial_delay_seconds": 1.2, "sip_answer_delay_seconds": 2, "sip_setup_to_first_audio_seconds": 7} {
		if n, sum := histCount(t, mt, name, nil); n != 1 || math.Abs(sum-w) > 1e-9 {
			t.Errorf("%s: %d samples, sum %v; want 1, %v", name, n, sum, w)
		}
	}
}

// TestMediaSummaryOnLineAndSpan: the RTP stream's final counters give rtp_loss_ratio and
// rtp_max_jitter_ms on the call ended line and the call span, and samples in
// sip_call_rtp_loss_ratio and sip_call_rtp_max_jitter_seconds.
func TestMediaSummaryOnLineAndSpan(t *testing.T) {
	var mt *telemetry.Metrics
	rec := tracetest.NewSpanRecorder()
	st := rtp.Stats{PacketsIn: 980, PacketsOut: 1000, Lost: 20, Jitter: 12 * time.Millisecond}
	r := newRig(t, withMetrics(t, &mt), withTracing(rec), func(_ *Config, d *Deps) {
		d.Streams = statsAlloc{fakeAlloc: d.Streams.(*fakeAlloc), st: st}
	})
	line := endedLine(r)
	id, d := r.connect(baseReq())
	r.answer(d)
	d.push(dialog.RemoteBye{})
	v := r.waitEnded(id)

	l := line()
	a := attrsOf(spansOf(t, rec, id, v, trace.SpanContext{}).call.Attributes())
	for k, w := range map[string]float64{attrLossRatio: 0.02, attrMaxJitter: 12} {
		if got, ok := l[k]; !ok || got.Kind() != slog.KindFloat64 || math.Abs(got.Float64()-w) > 1e-9 {
			t.Errorf("call ended %s = %v (set %v), want %v", k, got, ok, w)
		}
		if got, ok := a[attribute.Key(k)]; !ok || math.Abs(got.AsFloat64()-w) > 1e-9 {
			t.Errorf("call span %s = %v (set %v), want %v", k, got.AsInterface(), ok, w)
		}
	}
	for k, w := range map[string]int64{attrPacketsIn: 980, attrPacketsOut: 1000} {
		if l[k].Uint64() != uint64(w) || a[attribute.Key(k)].AsInt64() != w {
			t.Errorf("%s: line %v, span %v; want %d", k, l[k], a[attribute.Key(k)].AsInterface(), w)
		}
	}
	out := map[string]string{"consumer": string(agency), "direction": string(core.DirectionOutbound), "trunk": trunkID}
	for name, w := range map[string]float64{"sip_call_rtp_loss_ratio": 0.02, "sip_call_rtp_max_jitter_seconds": 0.012} {
		if n, sum := histCount(t, mt, name, out); n != 1 || math.Abs(sum-w) > 1e-9 {
			t.Errorf("%s: %d samples, sum %v; want 1, %v", name, n, sum, w)
		}
	}
}
