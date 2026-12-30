package telemetry

import (
	"runtime"
	"strconv"

	"go.opentelemetry.io/otel/attribute"
)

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

// TrunkNone is the trunk label of a sample that belongs to no trunk (an inbound
// INVITE that matched none).
const TrunkNone = "none"

// Invite counts one INVITE in sip_invites_total. result is a short enum such
// as answered, rejected, failed, no_route, refused. An empty trunk is
// recorded as TrunkNone.
func (m *Metrics) Invite(consumer, direction, trunk, result string) {
	m.add(mInvites, 1, consumer, direction, trunkLabel(trunk), result)
}

// FinalResponse counts a final INVITE response in sip_final_responses_total:
// for DirectionOutbound a response the trunk sent to our INVITE, for
// DirectionInbound a response the edge sent to the trunk's INVITE.
func (m *Metrics) FinalResponse(consumer, direction, trunk string, code int) {
	m.add(mFinalResponses, 1, consumer, direction, trunkLabel(trunk), codeLabel(code))
}

func trunkLabel(trunk string) string {
	if trunk == "" {
		return TrunkNone
	}
	return trunk
}

// CallEnded counts one ended call in sip_calls_ended_total. An empty reason
// is recorded as "none".
func (m *Metrics) CallEnded(consumer, direction, status, reason string) {
	if reason == "" {
		reason = "none"
	}
	m.add(mCallsEnded, 1, consumer, direction, status, reason)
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
func (m *Metrics) RTPPackets(consumer, trunk string, received, sent int64) {
	m.add(mRTPPacketsReceived, received, consumer, trunkLabel(trunk))
	m.add(mRTPPacketsSent, sent, consumer, trunkLabel(trunk))
}

// RTPLost adds n lost packets to sip_rtp_packets_lost_total.
func (m *Metrics) RTPLost(consumer, trunk string, n int64) {
	m.add(mRTPPacketsLost, n, consumer, trunkLabel(trunk))
}

// RTPJitter records one jitter sample in sip_rtp_jitter_seconds.
func (m *Metrics) RTPJitter(consumer, trunk string, seconds float64) {
	m.observe(mRTPJitter, seconds, consumer, trunkLabel(trunk))
}

// RTPForeignDrops adds packets dropped because latching refused their source.
func (m *Metrics) RTPForeignDrops(consumer string, n int64) {
	m.add(mRTPForeignDrops, n, consumer)
}

// RTPDTMFForeignSSRCDrops adds telephone-events dropped because their SSRC was not the
// call's audio SSRC.
func (m *Metrics) RTPDTMFForeignSSRCDrops(consumer string, n int64) {
	m.add(mRTPDTMFForeignSSRCDrops, n, consumer)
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
	if set, ok := dropAttrs[[2]string{transport, reason}]; ok {
		m.addSet(mUnknownSourceDrops, 1, set)
		return
	}
	m.add(mUnknownSourceDrops, 1, ConsumerNone, transport, reason)
}

// SIPParseError counts a SIP message from an allowed source that could not be
// parsed. The consumer label is ConsumerNone.
func (m *Metrics) SIPParseError() {
	m.addSet(mParseErrors, 1, parseErrorAttrs)
}

// The attribute sets of the counters a flood can drive at line rate (a drop per packet, a
// parse error per datagram), built once rather than per event.
var (
	parseErrorAttrs = attrs(mParseErrors, []string{ConsumerNone})
	dropAttrs       = func() map[[2]string]attribute.Set {
		sets := map[[2]string]attribute.Set{}
		for _, t := range []string{"udp", "tcp"} {
			for _, r := range []string{"unknown_source", "rate_limited", "stray_response", "too_large", "too_many_connections"} {
				sets[[2]string{t, r}] = attrs(mUnknownSourceDrops, []string{ConsumerNone, t, r})
			}
		}
		return sets
	}()
)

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
// replayed_nonce, throttled when a source is over its failed-token budget, ...).
func (m *Metrics) ControlAuthFailure(consumer, reason string) {
	m.add(mControlAuthFailures, 1, consumer, reason)
}

// IdempotencyHit counts a dial that reused an Idempotency-Key (outcome: replayed,
// body_mismatch, in_progress) or was meant for another process (boot_id_mismatch).
func (m *Metrics) IdempotencyHit(consumer, outcome string) {
	m.add(mIdempotencyHits, 1, consumer, outcome)
}

// LimitTrunkDown is the limit label of an outbound call refused because its
// trunk is down after failed OPTIONS probes.
const LimitTrunkDown = "trunk_down"

// LimitRefusal counts a call refused by a limit; limit is a limits.Limit
// value (consumer_channels, consumer_cps, trunk_channels, trunk_cps,
// global_channels, rtp_ports, system_resources, and for inbound INVITEs
// inbound_trunk_cps, inbound_unconfirmed_trunk, inbound_unconfirmed_consumer) or
// LimitTrunkDown.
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

// BuildInfo sets gossip_build_info{version,go_version} to 1. Calling it again
// replaces the previous series.
func (m *Metrics) BuildInfo(version string) {
	if m == nil {
		return
	}
	m.gauges[mBuildInfo].replace([]gaugeSeries{{set: attrs(mBuildInfo, []string{version, runtime.Version()}), v: 1}})
}

// Registration states of sip_registration_state.
const (
	RegistrationFailed      = 0
	RegistrationRegistering = 1
	RegistrationRegistered  = 2
)

// TrunkInventory is one trunk in an Inventory.
type TrunkInventory struct {
	Consumer, ID string
	// State is the health state: up, down or unknown.
	State string
	// Registration is RegistrationFailed, RegistrationRegistering or
	// RegistrationRegistered; HasRegistration is false when registration is
	// disabled (no sip_registration_state series).
	Registration    int
	HasRegistration bool
}

// Inventory is the configuration state exported by sip_trunks, sip_dids and
// sip_registration_state.
type Inventory struct {
	// Consumers are the configured consumers: each gets sip_trunks (one series
	// per state) and sip_dids series, zero when it has none.
	Consumers []string
	Trunks    []TrunkInventory
	// DIDs counts each consumer's DIDs.
	DIDs map[string]int
}

// Trunk health states of sip_trunks.
var trunkStates = []string{"up", "down", "unknown"}

// SetInventory replaces every sip_trunks, sip_dids and sip_registration_state
// series with inv, so deleted trunks and consumers disappear at once.
func (m *Metrics) SetInventory(inv Inventory) {
	if m == nil {
		return
	}
	type key struct{ consumer, state string }
	counts := map[key]int{}
	var regs []gaugeSeries
	for _, t := range inv.Trunks {
		counts[key{t.Consumer, t.State}]++
		if t.HasRegistration {
			regs = append(regs, gaugeSeries{set: attrs(mRegistrationState, []string{t.Consumer, t.ID}), v: float64(t.Registration)})
		}
	}
	var trunks, dids []gaugeSeries
	consumers := map[string]bool{}
	for _, c := range inv.Consumers {
		consumers[c] = true
	}
	for _, t := range inv.Trunks {
		consumers[t.Consumer] = true
	}
	for c := range consumers {
		for _, st := range trunkStates {
			trunks = append(trunks, gaugeSeries{set: attrs(mTrunks, []string{c, st}), v: float64(counts[key{c, st}])})
		}
		dids = append(dids, gaugeSeries{set: attrs(mDIDs, []string{c}), v: float64(inv.DIDs[c])})
	}
	m.gauges[mTrunks].replace(trunks)
	m.gauges[mDIDs].replace(dids)
	m.gauges[mRegistrationState].replace(regs)
}

// Panic counts a panic recovered in a per-call goroutine of component.
func (m *Metrics) Panic(consumer, component string) {
	m.add(mPanics, 1, consumer, component)
}

// HTTP servers and the reasons HTTPConnectionRefused takes.
const (
	HTTPServerControl = "control"
	HTTPServerOps     = "ops"
	HTTPRefusedPerIP  = "per_ip"
	HTTPRefusedTotal  = "total"
)

// HTTPConnectionRefused counts a connection the control or ops server (HTTPServerControl,
// HTTPServerOps) closed at accept over a cap (HTTPRefusedPerIP, HTTPRefusedTotal). The
// consumer label is ConsumerNone.
func (m *Metrics) HTTPConnectionRefused(server, reason string) {
	m.add(mHTTPConnsRefused, 1, ConsumerNone, server, reason)
}
