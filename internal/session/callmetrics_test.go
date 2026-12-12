package session

import (
	"testing"
	"time"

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
