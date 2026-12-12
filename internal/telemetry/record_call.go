package telemetry

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/metric"
)

// Results of the per-attempt histograms (sip_media_ws_connect_seconds,
// sip_callback_attempt_seconds, sip_recording_upload_seconds).
const (
	resultOK     = "ok"
	resultFailed = "failed"
)

func resultLabel(ok bool) string {
	if ok {
		return resultOK
	}
	return resultFailed
}

// Offer outcomes: the outcome label of sip_inbound_offer_seconds.
const (
	OfferAnswered = "answered"
	OfferInvalid  = "invalid"
	OfferRefused  = "refused"
	OfferTimeout  = "timeout"
	OfferError    = "error"
)

// Outcomes of sip_callback_attempts.
const (
	callbackDelivered = "delivered"
	callbackDropped   = "dropped"
)

// Trunk probe results: the result label of sip_trunk_probes_total.
const (
	ProbeOK       = "ok"
	ProbeTimeout  = "timeout"
	ProbeRejected = "rejected"
	ProbeError    = "error"
)

// Limit label values of sip_channel_limit.
const (
	ChannelLimitReserved = "reserved"
	ChannelLimitMax      = "max"
	ChannelLimitGlobal   = "global"
)

// minLossExpected is the number of expected packets below which a call's loss
// ratio is not recorded: a few packets make the ratio noise.
const minLossExpected = 50

// observeIn records v in histogram i with ctx, whose span (if any) the SDK may
// use for an exemplar. Negative values are ignored, as in observe.
func (m *Metrics) observeIn(ctx context.Context, i id, v float64, values ...string) {
	if m == nil || v < 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.histograms[i].Record(ctx, v, metric.WithAttributeSet(attrs(i, values)))
}

// PostDialDelay records the time from sending an outbound INVITE to its first
// 180 or 183 in sip_post_dial_delay_seconds. ctx carries the call's span.
func (m *Metrics) PostDialDelay(ctx context.Context, consumer, trunk string, d time.Duration) {
	m.observeIn(ctx, mPostDialDelay, d.Seconds(), consumer, trunkLabel(trunk))
}

// AnswerDelay records the time from the INVITE to the answer (outbound: 2xx
// received; inbound: our 200 sent) in sip_answer_delay_seconds.
func (m *Metrics) AnswerDelay(ctx context.Context, consumer, direction, trunk string, d time.Duration) {
	m.observeIn(ctx, mAnswerDelay, d.Seconds(), consumer, direction, trunkLabel(trunk))
}

// SetupToFirstAudio records the time from the INVITE to the first trunk audio
// frame on the consumer's socket in sip_setup_to_first_audio_seconds.
func (m *Metrics) SetupToFirstAudio(ctx context.Context, consumer, direction, trunk string, d time.Duration) {
	m.observeIn(ctx, mSetupToFirstAudio, d.Seconds(), consumer, direction, trunkLabel(trunk))
}

// MediaWSConnect records one media socket dial (reconnects included) in
// sip_media_ws_connect_seconds, with result ok or failed.
func (m *Metrics) MediaWSConnect(ctx context.Context, consumer string, ok bool, d time.Duration) {
	m.observeIn(ctx, mMediaWSConnect, d.Seconds(), consumer, resultLabel(ok))
}

// CallMediaSummary is one answered call's media quality, recorded once at its end.
type CallMediaSummary struct {
	Expected  int64         // packets expected (received + lost); loss is recorded only from 50
	Lost      int64         // negative (duplicates) counts as 0
	MaxJitter time.Duration // 0 with no sample: not recorded
	WSLosses  int           // media socket losses during the call
}

// CallMedia records an answered call's media summary: sip_call_rtp_loss_ratio
// (only with at least 50 expected packets), sip_call_rtp_max_jitter_seconds
// (only with a jitter sample) and sip_call_media_ws_losses.
func (m *Metrics) CallMedia(ctx context.Context, consumer, direction, trunk string, s CallMediaSummary) {
	if m == nil {
		return
	}
	trunk = trunkLabel(trunk)
	if s.Expected >= minLossExpected {
		lost := min(max(s.Lost, 0), s.Expected)
		m.observeIn(ctx, mCallRTPLossRatio, float64(lost)/float64(s.Expected), consumer, direction, trunk)
	}
	if s.MaxJitter > 0 {
		m.observeIn(ctx, mCallRTPMaxJitter, s.MaxJitter.Seconds(), consumer, direction, trunk)
	}
	m.observeIn(ctx, mCallMediaWSLosses, float64(s.WSLosses), consumer, direction)
}

// CallbackAttempt records one callback delivery attempt in
// sip_callback_attempt_seconds; ok is a 2xx from the consumer.
func (m *Metrics) CallbackAttempt(ctx context.Context, consumer, event string, ok bool, d time.Duration) {
	m.observeIn(ctx, mCallbackAttemptSeconds, d.Seconds(), consumer, event, resultLabel(ok))
}

// CallbackSettled records the number of attempts of a callback at its final
// outcome (delivered or dropped) in sip_callback_attempts. A callback dropped
// before any attempt records 0.
func (m *Metrics) CallbackSettled(consumer, event string, delivered bool, attempts int) {
	outcome := callbackDropped
	if delivered {
		outcome = callbackDelivered
	}
	m.observe(mCallbackAttempts, float64(attempts), consumer, event, outcome)
}

// InboundOffer records an inbound offer's response time (first send to result)
// in sip_inbound_offer_seconds; outcome is one of the Offer* values.
func (m *Metrics) InboundOffer(ctx context.Context, consumer, outcome string, d time.Duration) {
	m.observeIn(ctx, mInboundOfferSeconds, d.Seconds(), consumer, outcome)
}

// RecordingUploadAttempt records one recording upload attempt in
// sip_recording_upload_seconds.
func (m *Metrics) RecordingUploadAttempt(ctx context.Context, consumer string, ok bool, d time.Duration) {
	m.observeIn(ctx, mRecordingUploadSeconds, d.Seconds(), consumer, resultLabel(ok))
}

// RecordingSize records the size of a stored recording in
// sip_recording_size_bytes.
func (m *Metrics) RecordingSize(consumer string, bytes int64) {
	m.observe(mRecordingSizeBytes, float64(bytes), consumer)
}

// TrunkProbe counts one OPTIONS probe in sip_trunk_probes_total (result is
// one of the Probe* values) and, for ProbeOK only, records its round trip in
// sip_trunk_probe_seconds.
func (m *Metrics) TrunkProbe(consumer, trunk, result string, rtt time.Duration) {
	m.add(mTrunkProbes, 1, consumer, trunk, result)
	if result == ProbeOK {
		m.observe(mTrunkProbeSeconds, rtt.Seconds(), consumer, trunk)
	}
}

// ConsumerChannelLimit is one consumer's channel quotas in ChannelLimits.
type ConsumerChannelLimit struct {
	Consumer      string
	Reserved, Max int
}

// ChannelLimits are the configured channel quotas exported by
// sip_channel_limit.
type ChannelLimits struct {
	Global    int
	Consumers []ConsumerChannelLimit
}

// SetChannelLimits replaces every sip_channel_limit series with l: reserved
// and max per consumer, and global with consumer none.
func (m *Metrics) SetChannelLimits(l ChannelLimits) {
	if m == nil {
		return
	}
	series := make([]gaugeSeries, 0, 1+2*len(l.Consumers))
	series = append(series, gaugeSeries{set: attrs(mChannelLimit, []string{ConsumerNone, ChannelLimitGlobal}), v: float64(l.Global)})
	for _, c := range l.Consumers {
		series = append(series,
			gaugeSeries{set: attrs(mChannelLimit, []string{c.Consumer, ChannelLimitReserved}), v: float64(c.Reserved)},
			gaugeSeries{set: attrs(mChannelLimit, []string{c.Consumer, ChannelLimitMax}), v: float64(c.Max)})
	}
	m.gauges[mChannelLimit].replace(series)
}
