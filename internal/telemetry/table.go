package telemetry

// Kind is the instrument type of a metric.
type Kind int

// Metric kinds. The Prometheus type each one is exposed as is in Kind.String.
const (
	// Counter is a monotonic count (Prometheus counter).
	Counter Kind = iota + 1
	// UpDown is a count that goes up and down (Prometheus gauge).
	UpDown
	// Gauge is a value set to its current level (Prometheus gauge). Series can
	// be removed, so a deleted trunk does not linger.
	Gauge
	// Histogram is a distribution of observations (Prometheus histogram).
	Histogram
)

// String returns the Prometheus type name.
func (k Kind) String() string {
	switch k {
	case Counter:
		return "counter"
	case UpDown, Gauge:
		return "gauge"
	case Histogram:
		return "histogram"
	}
	return "unknown"
}

// Def describes one metric. Name is the final exposed Prometheus name: the
// exporter adds no suffixes (histograms still get _bucket, _sum and _count).
type Def struct {
	Name   string
	Kind   Kind
	Unit   string // UCUM-style unit, for the manifest and OTel ("1" for counts)
	Labels []string
	Help   string
	// Buckets are the explicit histogram boundaries (Histogram only).
	Buckets []float64
}

// Label keys. Every metric carries LabelConsumer first.
const (
	LabelConsumer  = "consumer"
	LabelDirection = "direction"
	LabelResult    = "result"
	LabelCode      = "code"
	LabelTrunk     = "trunk"
	LabelReason    = "reason"
	LabelTransport = "transport"
	LabelEvent     = "event"
	LabelRoute     = "route"
	LabelMethod    = "method"
	LabelOutcome   = "outcome"
	LabelLimit     = "limit"
	LabelComponent = "component"
)

// Consumer label values for samples that are not attributed to a consumer.
const (
	// ConsumerNone marks a sample that by nature belongs to no consumer
	// (process state, packets from unknown sources).
	ConsumerNone = "none"
	// ConsumerUnknown marks a sample whose consumer could not be determined
	// (for example an unauthenticated control request). An empty consumer
	// argument is recorded as ConsumerUnknown.
	ConsumerUnknown = "unknown"
)

// id indexes table.
type id int

const (
	mCallsActive id = iota
	mInvites
	mFinalResponses
	mCodecRejects
	mOfferTimeouts
	mTrunkUp
	mRegisterFailures
	mRTPPacketsReceived
	mRTPPacketsSent
	mRTPPacketsLost
	mRTPJitter
	mRTPForeignDrops
	mRTPInvalidDrops
	mRTPUnderruns
	mMediaWSDropped
	mMediaWSInvalid
	mMediaWSReconnects
	mRecordingUploads
	mRecordingUploadFailures
	mRecordingGiveUps
	mRecordingSpoolFiles
	mRecordingSpoolBytes
	mUnknownSourceDrops
	mCallbacksDelivered
	mCallbackDeliverySeconds
	mCallbacksRetried
	mCallbacksDropped
	mControlRequests
	mControlRequestSeconds
	mControlAuthFailures
	mIdempotencyHits
	mLimitRefusals
	mDIDPuts
	mDrainState
	mPanics
	numMetrics
)

var (
	jitterBuckets   = []float64{0.001, 0.0025, 0.005, 0.01, 0.02, 0.03, 0.05, 0.08, 0.12, 0.2}
	latencyBuckets  = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}
	deliveryBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 300}
)

// table is the single source of truth for every metric GosSIP exposes. It is
// rendered to docs/metrics.md by TestManifest.
var table = [numMetrics]Def{
	mCallsActive: {"sip_calls_active", UpDown, "{call}",
		[]string{LabelConsumer, LabelDirection},
		"Calls currently in progress (from INVITE to teardown).", nil},
	mInvites: {"sip_invites_total", Counter, "{invite}",
		[]string{LabelConsumer, LabelDirection, LabelResult},
		"INVITEs sent (outbound) or received (inbound), by outcome.", nil},
	mFinalResponses: {"sip_final_responses_total", Counter, "{response}",
		[]string{LabelConsumer, LabelCode},
		"Final SIP responses to INVITEs, by status code.", nil},
	mCodecRejects: {"sip_codec_rejections_total", Counter, "{call}",
		[]string{LabelConsumer, LabelDirection},
		"Calls refused because the peer offered no G.711 codec (488).", nil},
	mOfferTimeouts: {"sip_inbound_offer_timeouts_total", Counter, "{call}",
		[]string{LabelConsumer},
		"Inbound offers the consumer did not answer within the budget.", nil},
	mTrunkUp: {"sip_trunk_up", Gauge, "1",
		[]string{LabelConsumer, LabelTrunk},
		"1 if the trunk's last health probe succeeded, 0 otherwise.", nil},
	mRegisterFailures: {"sip_register_failures_total", Counter, "{failure}",
		[]string{LabelConsumer, LabelTrunk, LabelReason},
		"Failed REGISTER attempts, by reason.", nil},
	mRTPPacketsReceived: {"sip_rtp_packets_received_total", Counter, "{packet}",
		[]string{LabelConsumer},
		"RTP packets accepted from trunks.", nil},
	mRTPPacketsSent: {"sip_rtp_packets_sent_total", Counter, "{packet}",
		[]string{LabelConsumer},
		"RTP packets sent to trunks.", nil},
	mRTPPacketsLost: {"sip_rtp_packets_lost_total", Counter, "{packet}",
		[]string{LabelConsumer},
		"RTP packets lost on receive (RFC 3550 cumulative loss).", nil},
	mRTPJitter: {"sip_rtp_jitter_seconds", Histogram, "s",
		[]string{LabelConsumer},
		"RTP interarrival jitter samples (RFC 3550).", jitterBuckets},
	mRTPForeignDrops: {"sip_rtp_foreign_drops_total", Counter, "{packet}",
		[]string{LabelConsumer},
		"RTP packets dropped because they came from a source latching refused.", nil},
	mRTPInvalidDrops: {"sip_rtp_invalid_drops_total", Counter, "{packet}",
		[]string{LabelConsumer},
		"Packets on an RTP port dropped as invalid (not RTP, unknown payload type or size).", nil},
	mRTPUnderruns: {"sip_rtp_underruns_total", Counter, "{frame}",
		[]string{LabelConsumer},
		"Silence frames played for lack of audio (jitter buffer underruns).", nil},
	mMediaWSDropped: {"sip_media_ws_dropped_frames_total", Counter, "{frame}",
		[]string{LabelConsumer, LabelDirection},
		"Media frames dropped (to_consumer: full WebSocket send queue, or no socket while reconnecting; to_trunk: full play-out queue).", nil},
	mMediaWSInvalid: {"sip_media_ws_invalid_frames_total", Counter, "{frame}",
		[]string{LabelConsumer, LabelReason},
		"Frames from the consumer's media WebSocket dropped as invalid.", nil},
	mMediaWSReconnects: {"sip_media_ws_reconnects_total", Counter, "{reconnect}",
		[]string{LabelConsumer, LabelResult},
		"Media WebSocket reconnects after a mid-call drop (result: ok, or failed when the reconnect window passed).", nil},
	mRecordingUploads: {"sip_recording_uploads_total", Counter, "{upload}",
		[]string{LabelConsumer},
		"Recordings uploaded to object storage.", nil},
	mRecordingUploadFailures: {"sip_recording_upload_failures_total", Counter, "{failure}",
		[]string{LabelConsumer},
		"Failed recording upload attempts (the file stays in the spool).", nil},
	mRecordingGiveUps: {"sip_recording_give_ups_total", Counter, "{recording}",
		[]string{LabelConsumer},
		"Recordings given up (upload failing for the maximum spool age, audio lost, or not queued); a recording callback with status failed is sent.", nil},
	mRecordingSpoolFiles: {"sip_recording_spool_files", Gauge, "{file}",
		[]string{LabelConsumer},
		"Recordings waiting in the local spool (consumer is always none: one total for the process).", nil},
	mRecordingSpoolBytes: {"sip_recording_spool_bytes", Gauge, "By",
		[]string{LabelConsumer},
		"Bytes of recordings waiting in the local spool (consumer is always none: one total for the process).", nil},
	mUnknownSourceDrops: {"sip_unknown_source_drops_total", Counter, "{packet}",
		[]string{LabelConsumer, LabelTransport, LabelReason},
		"SIP packets or connections dropped by the source filter (consumer is always none; reason unknown_source, rate_limited or too_many_connections).", nil},
	mCallbacksDelivered: {"sip_callbacks_delivered_total", Counter, "{callback}",
		[]string{LabelConsumer, LabelEvent},
		"Callbacks the consumer acknowledged with 2xx.", nil},
	mCallbackDeliverySeconds: {"sip_callback_delivery_seconds", Histogram, "s",
		[]string{LabelConsumer, LabelEvent},
		"Time from queueing a callback to its successful delivery, retries included.", deliveryBuckets},
	mCallbacksRetried: {"sip_callbacks_retried_total", Counter, "{attempt}",
		[]string{LabelConsumer, LabelEvent, LabelReason},
		"Callback attempts that failed and will be retried.", nil},
	mCallbacksDropped: {"sip_callbacks_dropped_total", Counter, "{callback}",
		[]string{LabelConsumer, LabelEvent, LabelReason},
		"Callbacks abandoned without delivery.", nil},
	mControlRequests: {"sip_control_requests_total", Counter, "{request}",
		[]string{LabelConsumer, LabelRoute, LabelMethod, LabelCode},
		"Control API requests, by route pattern and HTTP status.", nil},
	mControlRequestSeconds: {"sip_control_request_seconds", Histogram, "s",
		[]string{LabelConsumer, LabelRoute, LabelMethod},
		"Control API request latency.", latencyBuckets},
	mControlAuthFailures: {"sip_control_auth_failures_total", Counter, "{request}",
		[]string{LabelConsumer, LabelReason},
		"Control API requests refused by authentication or signature checks.", nil},
	mIdempotencyHits: {"sip_control_idempotency_hits_total", Counter, "{request}",
		[]string{LabelConsumer, LabelOutcome},
		"Requests that reused an Idempotency-Key (replayed, conflict, in_progress).", nil},
	mLimitRefusals: {"sip_limit_refusals_total", Counter, "{call}",
		[]string{LabelConsumer, LabelLimit},
		"Calls refused by a quota or capacity limit.", nil},
	mDIDPuts: {"sip_did_puts_total", Counter, "{request}",
		[]string{LabelConsumer, LabelResult},
		"PUT /v1/dids/{number} requests, by result (created, replaced, owned_by_other, trunk_not_found, invalid, limit_reached); a rising owned_by_other rate suggests number enumeration.", nil},
	mDrainState: {"sip_drain_state", Gauge, "1",
		[]string{LabelConsumer},
		"1 while the process is draining, 0 while serving (consumer is always none).", nil},
	mPanics: {"sip_panics_total", Counter, "{panic}",
		[]string{LabelConsumer, LabelComponent},
		"Panics recovered in a per-call goroutine (component session, media, rtp, ws, callbacks, recorder or inbound); the call ends with internal_error, or for callbacks and recorder only the event or recording is lost.", nil},
}

// Definitions returns a copy of the metric table, in table order.
func Definitions() []Def {
	out := make([]Def, len(table))
	for i, d := range table {
		d.Labels = append([]string(nil), d.Labels...)
		d.Buckets = append([]float64(nil), d.Buckets...)
		out[i] = d
	}
	return out
}
