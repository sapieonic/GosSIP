package telemetry

import "strconv"

// Label values used by more than one caller.
const (
	DirectionInbound    = "inbound"
	DirectionOutbound   = "outbound"
	DirectionToConsumer = "to_consumer" // media from trunk to consumer
	DirectionToTrunk    = "to_trunk"    // media from consumer to trunk
)

// codeLabel renders a status code, folding anything outside 100–699 into
// "other" so a hostile peer cannot mint series.
func codeLabel(code int) string {
	if code < 100 || code > 699 {
		return "other"
	}
	return strconv.Itoa(code)
}

func boolValue(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// CallsActive adds delta (+1 on start, -1 on end) to sip_calls_active.
func (m *Metrics) CallsActive(consumer, direction string, delta int64) {
	m.addUpDown(mCallsActive, delta, consumer, direction)
}

// Invite counts one INVITE in sip_invites_total. result is a short enum such
// as answered, rejected, failed, no_route, refused.
func (m *Metrics) Invite(consumer, direction, result string) {
	m.add(mInvites, 1, consumer, direction, result)
}

// FinalResponse counts a final INVITE response in sip_final_responses_total.
func (m *Metrics) FinalResponse(consumer string, code int) {
	m.add(mFinalResponses, 1, consumer, codeLabel(code))
}

// CodecReject counts a call refused for lack of G.711 (488).
func (m *Metrics) CodecReject(consumer, direction string) {
	m.add(mCodecRejects, 1, consumer, direction)
}

// OfferTimeout counts an inbound offer the consumer did not answer in time.
func (m *Metrics) OfferTimeout(consumer string) {
	m.add(mOfferTimeouts, 1, consumer)
}

// TrunkUp sets sip_trunk_up for the trunk to 1 or 0.
func (m *Metrics) TrunkUp(consumer, trunk string, up bool) {
	m.set(mTrunkUp, boolValue(up), consumer, trunk)
}

// TrunkForget removes the trunk's sip_trunk_up series (trunk deleted).
func (m *Metrics) TrunkForget(consumer, trunk string) {
	m.forget(mTrunkUp, consumer, trunk)
}

// RegisterFailure counts a failed REGISTER (reason: timeout, auth, rejected,
// error, ...).
func (m *Metrics) RegisterFailure(consumer, trunk, reason string) {
	m.add(mRegisterFailures, 1, consumer, trunk, reason)
}

// RTPPackets adds packets received from and sent to the trunk.
func (m *Metrics) RTPPackets(consumer string, received, sent int64) {
	m.add(mRTPPacketsReceived, received, consumer)
	m.add(mRTPPacketsSent, sent, consumer)
}

// RTPLost adds n lost packets to sip_rtp_packets_lost_total.
func (m *Metrics) RTPLost(consumer string, n int64) {
	m.add(mRTPPacketsLost, n, consumer)
}

// RTPJitter records one jitter sample in sip_rtp_jitter_seconds.
func (m *Metrics) RTPJitter(consumer string, seconds float64) {
	m.observe(mRTPJitter, seconds, consumer)
}

// RTPForeignDrops adds packets dropped because latching refused their source.
func (m *Metrics) RTPForeignDrops(consumer string, n int64) {
	m.add(mRTPForeignDrops, n, consumer)
}

// RTPInvalidDrops adds packets dropped as invalid on an RTP port.
func (m *Metrics) RTPInvalidDrops(consumer string, n int64) {
	m.add(mRTPInvalidDrops, n, consumer)
}

// RTPUnderruns adds silence frames played for lack of audio.
func (m *Metrics) RTPUnderruns(consumer string, n int64) {
	m.add(mRTPUnderruns, n, consumer)
}

// MediaWSDropped adds n frames dropped on a full queue; direction is
// DirectionToConsumer or DirectionToTrunk.
func (m *Metrics) MediaWSDropped(consumer, direction string, n int64) {
	m.add(mMediaWSDropped, n, consumer, direction)
}

// MediaWSInvalid counts one invalid frame from the consumer's media socket.
func (m *Metrics) MediaWSInvalid(consumer, reason string) {
	m.add(mMediaWSInvalid, 1, consumer, reason)
}

// Results of sip_media_ws_reconnects_total.
const (
	ReconnectOK     = "ok"
	ReconnectFailed = "failed"
)

// MediaWSReconnect counts one media socket reconnect with its result (ReconnectOK or
// ReconnectFailed).
func (m *Metrics) MediaWSReconnect(consumer, result string) {
	m.add(mMediaWSReconnects, 1, consumer, result)
}

// RecordingUpload counts a successful recording upload.
func (m *Metrics) RecordingUpload(consumer string) {
	m.add(mRecordingUploads, 1, consumer)
}

// RecordingUploadFailure counts a failed recording upload attempt.
func (m *Metrics) RecordingUploadFailure(consumer string) {
	m.add(mRecordingUploadFailures, 1, consumer)
}

// RecordingGiveUp counts a recording given up (status failed).
func (m *Metrics) RecordingGiveUp(consumer string) {
	m.add(mRecordingGiveUps, 1, consumer)
}

// RecordingTruncated counts an uploaded recording whose audio was cut short by a
// spool write error (recording.truncated: true).
func (m *Metrics) RecordingTruncated(consumer string) {
	m.add(mRecordingTruncated, 1, consumer)
}

// RecordingSpool sets the spool gauges. Use ConsumerNone for a process-wide
// total.
func (m *Metrics) RecordingSpool(consumer string, files, bytes int64) {
	m.set(mRecordingSpoolFiles, float64(files), consumer)
	m.set(mRecordingSpoolBytes, float64(bytes), consumer)
}

// UnknownSourceDrop counts a SIP packet or connection the source filter
// dropped. The consumer label is ConsumerNone; the source IP is not a label.
func (m *Metrics) UnknownSourceDrop(reason, transport string) {
	m.add(mUnknownSourceDrops, 1, ConsumerNone, transport, reason)
}

// CallbackDelivered counts a delivered callback and records its queue-to-2xx
// time.
func (m *Metrics) CallbackDelivered(consumer, event string, seconds float64) {
	m.add(mCallbacksDelivered, 1, consumer, event)
	m.observe(mCallbackDeliverySeconds, seconds, consumer, event)
}

// CallbackRetried counts a failed callback attempt that will be retried.
func (m *Metrics) CallbackRetried(consumer, event, reason string) {
	m.add(mCallbacksRetried, 1, consumer, event, reason)
}

// CallbackDropped counts an abandoned callback.
func (m *Metrics) CallbackDropped(consumer, event, reason string) {
	m.add(mCallbacksDropped, 1, consumer, event, reason)
}

// ControlRequest counts a control API request and records its latency. route
// is the mux pattern (for example "POST /v1/calls"), never the raw path;
// consumer is ConsumerUnknown when the request was not authenticated.
func (m *Metrics) ControlRequest(consumer, route, method string, code int, seconds float64) {
	m.add(mControlRequests, 1, consumer, route, method, codeLabel(code))
	m.observe(mControlRequestSeconds, seconds, consumer, route, method)
}

// ControlAuthFailure counts a request refused by authentication or signature
// checks (reason: missing_token, bad_token, bad_signature, stale_timestamp,
// replayed_nonce, ...).
func (m *Metrics) ControlAuthFailure(consumer, reason string) {
	m.add(mControlAuthFailures, 1, consumer, reason)
}

// IdempotencyHit counts a request that reused an Idempotency-Key (outcome:
// replayed, conflict, in_progress).
func (m *Metrics) IdempotencyHit(consumer, outcome string) {
	m.add(mIdempotencyHits, 1, consumer, outcome)
}

// LimitRefusal counts a call refused by a limit; limit is a limits.Limit
// value (consumer_channels, consumer_cps, trunk_channels, trunk_cps,
// global_channels, rtp_ports, system_resources).
func (m *Metrics) LimitRefusal(consumer, limit string) {
	m.add(mLimitRefusals, 1, consumer, limit)
}

// DIDPut counts a PUT of a DID (result: a dids.PutResult value such as created,
// replaced, owned_by_other).
func (m *Metrics) DIDPut(consumer, result string) {
	m.add(mDIDPuts, 1, consumer, result)
}

// Draining sets sip_drain_state.
func (m *Metrics) Draining(draining bool) {
	m.set(mDrainState, boolValue(draining), ConsumerNone)
}
