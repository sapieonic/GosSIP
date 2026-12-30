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
	// ObservedCounter is a monotonic count owned elsewhere and read at
	// collection time (Prometheus counter), such as the OTLP export statistics.
	ObservedCounter
)

// String returns the Prometheus type name.
func (k Kind) String() string {
	switch k {
	case Counter, ObservedCounter:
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
	Name string
	Kind Kind
	// Unit is the UCUM unit, for the manifest and OTel: "s", "By", "1" (a
	// dimensionless ratio, histograms only) or a braced annotation such as
	// "{call}" for counts and "{state}" for enumerations, so Mimir adds no
	// suffix to the name.
	Unit   string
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
	LabelStatus    = "status"
	LabelState     = "state"
	LabelVersion   = "version"
	LabelGoVersion = "go_version"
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
	mRTPDTMFForeignSSRCDrops
	mRTPInvalidDrops
	mRTPUnderruns
	mMediaWSDropped
	mMediaWSInvalid
	mMediaWSReconnects
	mRecordingUploads
	mRecordingUploadFailures
	mRecordingGiveUps
	mRecordingTruncated
	mRecordingSpoolFiles
	mRecordingSpoolBytes
	mUnknownSourceDrops
	mParseErrors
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
	mCallsEnded
	mRegistrationState
	mTrunks
	mDIDs
	mBuildInfo
	mPanics
	mHTTPConnsRefused
	// Call setup and media quality (design §3.1).
	mPostDialDelay
	mAnswerDelay
	mSetupToFirstAudio
	mMediaWSConnect
	mCallRTPLossRatio
	mCallRTPMaxJitter
	mCallMediaWSLosses
	mCallbackAttempts
	mCallbackAttemptSeconds
	mInboundOfferSeconds
	mRecordingUploadSeconds
	mRecordingSizeBytes
	// Dashboard and rules (design §3.2).
	mTrunkProbes
	mTrunkProbeSeconds
	mChannelLimit
	mProcessStartTime
	mProcessOpenFDs
	mProcessMaxFDs
	mGoGoroutines
	mGoMemoryHeap
	// OTLP export health (design §4).
	mOTelExported
	mOTelDropped
	mOTelExportFailures
	mOTelQueueItems
	numMetrics
)

var (
	jitterBuckets   = []float64{0.001, 0.0025, 0.005, 0.01, 0.02, 0.03, 0.05, 0.06, 0.08, 0.12, 0.2}
	latencyBuckets  = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}
	deliveryBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 300}

	postDialBuckets  = []float64{0.25, 0.5, 1, 2, 3, 4, 6, 8, 12, 20, 30}
	answerBuckets    = []float64{1, 2, 3, 5, 8, 12, 20, 30, 45, 60, 90, 120}
	wsConnectBuckets = []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 3}
	lossRatioBuckets = []float64{0.001, 0.0025, 0.005, 0.01, 0.02, 0.03, 0.05, 0.1, 0.2, 0.5}
	wsLossBuckets    = []float64{0, 1, 2, 3, 5, 10}
	attemptBuckets   = []float64{1, 2, 3, 4, 6, 8, 12, 16, 24}
	offerBuckets     = []float64{0.05, 0.1, 0.25, 0.5, 0.75, 1, 1.5, 2, 3, 4, 6}
	uploadBuckets    = []float64{0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300}
	sizeBuckets      = []float64{64 << 10, 256 << 10, 1 << 20, 4 << 20, 16 << 20, 64 << 20, 256 << 20, 1 << 30}
	probeBuckets     = []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 4}
)

// table is the single source of truth for every metric GosSIP exposes. It is
// rendered to docs/metrics.md by TestManifest.
var table = [numMetrics]Def{
	mCallsActive: {"sip_calls_active", UpDown, "{call}",
		[]string{LabelConsumer, LabelDirection},
		"Calls currently in progress (from INVITE to teardown).", nil},
	mInvites: {"sip_invites_total", Counter, "{invite}",
		[]string{LabelConsumer, LabelDirection, LabelTrunk, LabelResult},
		"INVITEs sent (outbound) or received (inbound), counted once at their outcome (answered, a call status, or an inbound refusal such as no_trunk); trunk is the trunk id, none for an inbound INVITE that matched no DID on a trunk. Outbound requests refused before an INVITE is sent are in sip_limit_refusals_total.", nil},
	mFinalResponses: {"sip_final_responses_total", Counter, "{response}",
		[]string{LabelConsumer, LabelDirection, LabelTrunk, LabelCode},
		"Final responses to INVITEs, by status code: direction outbound counts the responses the trunk sent to our INVITEs (carrier view), inbound the responses the edge sent to the trunk's INVITEs (our refusals and answers). A 2xx counts as 200; codes outside 100-699 are other.", nil},
	mCodecRejects: {"sip_codec_rejections_total", Counter, "{call}",
		[]string{LabelConsumer, LabelDirection},
		"Calls refused because the peer offered no G.711 codec (488).", nil},
	mOfferTimeouts: {"sip_inbound_offer_timeouts_total", Counter, "{call}",
		[]string{LabelConsumer},
		"Inbound offers the consumer did not answer within the budget.", nil},
	mTrunkUp: {"sip_trunk_up", Gauge, "{state}",
		[]string{LabelConsumer, LabelTrunk},
		"1 if the trunk's last health probe succeeded, 0 otherwise.", nil},
	mRegisterFailures: {"sip_register_failures_total", Counter, "{failure}",
		[]string{LabelConsumer, LabelTrunk, LabelReason},
		"Failed REGISTER attempts, by reason.", nil},
	mRTPPacketsReceived: {"sip_rtp_packets_received_total", Counter, "{packet}",
		[]string{LabelConsumer, LabelTrunk},
		"RTP packets accepted from trunks.", nil},
	mRTPPacketsSent: {"sip_rtp_packets_sent_total", Counter, "{packet}",
		[]string{LabelConsumer, LabelTrunk},
		"RTP packets sent to trunks.", nil},
	mRTPPacketsLost: {"sip_rtp_packets_lost_total", Counter, "{packet}",
		[]string{LabelConsumer, LabelTrunk},
		"RTP packets lost on receive (RFC 3550 cumulative loss).", nil},
	mRTPJitter: {"sip_rtp_jitter_seconds", Histogram, "s",
		[]string{LabelConsumer, LabelTrunk},
		"RTP interarrival jitter samples (RFC 3550).", jitterBuckets},
	mRTPForeignDrops: {"sip_rtp_foreign_drops_total", Counter, "{packet}",
		[]string{LabelConsumer},
		"RTP packets dropped because they came from a source latching refused.", nil},
	mRTPDTMFForeignSSRCDrops: {"sip_rtp_dtmf_foreign_ssrc_drops_total", Counter, "{packet}",
		[]string{LabelConsumer},
		"RFC 4733 telephone-event packets from the latched source dropped because their SSRC was not the call's audio SSRC (also in sip_rtp_foreign_drops_total); a steady rate means a gateway that sends DTMF as a separate RTP stream, whose digits are lost.", nil},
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
		"Media WebSocket reconnects after a mid-call drop (result: ok when a resumed socket is alive, or failed when the reconnect window passed without one).", nil},
	mRecordingUploads: {"sip_recording_uploads_total", Counter, "{upload}",
		[]string{LabelConsumer},
		"Recordings uploaded to object storage.", nil},
	mRecordingUploadFailures: {"sip_recording_upload_failures_total", Counter, "{failure}",
		[]string{LabelConsumer},
		"Failed recording upload attempts (the file stays in the spool).", nil},
	mRecordingGiveUps: {"sip_recording_give_ups_total", Counter, "{recording}",
		[]string{LabelConsumer},
		"Recordings given up (upload failing for the maximum spool age, audio lost, or not queued); a recording callback with status failed is sent.", nil},
	mRecordingTruncated: {"sip_recording_truncated_total", Counter, "{recording}",
		[]string{LabelConsumer},
		"Recordings uploaded truncated: a spool write failed (disk full, I/O error), or the process stopped mid-call and the file was repaired at the next start, and only the audio written until then was uploaded; the recording callback has truncated: true.", nil},
	mRecordingSpoolFiles: {"sip_recording_spool_files", Gauge, "{file}",
		[]string{LabelConsumer},
		"Recordings waiting in the local spool (consumer is always none: one total for the process).", nil},
	mRecordingSpoolBytes: {"sip_recording_spool_bytes", Gauge, "By",
		[]string{LabelConsumer},
		"Bytes of recordings waiting in the local spool (consumer is always none: one total for the process).", nil},
	mUnknownSourceDrops: {"sip_unknown_source_drops_total", Counter, "{packet}",
		[]string{LabelConsumer, LabelTransport, LabelReason},
		"SIP packets or connections dropped by the source filter (consumer is always none; reason unknown_source, rate_limited, too_many_connections, stray_response or too_large).", nil},
	mParseErrors: {"sip_parse_errors_total", Counter, "{message}",
		[]string{LabelConsumer},
		"SIP messages from allowed sources that could not be parsed (consumer is always none). Each is logged without its content, at most a few lines a second (ADR 0040).", nil},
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
		"Dials that reused an Idempotency-Key (replayed, body_mismatch, in_progress) or named another process in X-Gossip-Expected-Boot-Id (boot_id_mismatch).", nil},
	mLimitRefusals: {"sip_limit_refusals_total", Counter, "{call}",
		[]string{LabelConsumer, LabelLimit},
		"Outbound calls refused before an INVITE was sent, and inbound INVITEs refused, by a quota or capacity limit (consumer_channels, consumer_cps, trunk_channels, trunk_cps, global_channels, rtp_ports, system_resources; inbound only: inbound_trunk_cps, inbound_unconfirmed_trunk, inbound_unconfirmed_consumer), or outbound because the trunk is down after failed OPTIONS probes (trunk_down).", nil},
	mDIDPuts: {"sip_did_puts_total", Counter, "{request}",
		[]string{LabelConsumer, LabelResult},
		"PUT /v1/dids/{number} requests, by result (created, replaced, owned_by_other, trunk_not_found, invalid, limit_reached, not_allowed: outside the consumer's GOSSIP_CONSUMER_<ID>_DID_PREFIXES); a rising owned_by_other rate suggests number enumeration.", nil},
	mDrainState: {"sip_drain_state", Gauge, "{state}",
		[]string{LabelConsumer},
		"1 while the process is draining, 0 while serving (consumer is always none).", nil},
	mCallsEnded: {"sip_calls_ended_total", Counter, "{call}",
		[]string{LabelConsumer, LabelDirection, LabelStatus, LabelReason},
		"Calls ended, counted exactly once per call id (failures before any 1xx included), by final status and reason (none when the status has no reason).", nil},
	mRegistrationState: {"sip_registration_state", Gauge, "{state}",
		[]string{LabelConsumer, LabelTrunk},
		"REGISTER state of each trunk with registration enabled, read at scrape time: 0 failed, 1 registering, 2 registered. Trunks without registration have no series.", nil},
	mTrunks: {"sip_trunks", Gauge, "{trunk}",
		[]string{LabelConsumer, LabelState},
		"Trunks pushed by each consumer, by health state (up, down, unknown), read at scrape time. Every configured consumer always has the three series, so a drop of the sum (for example to 0 after a restart) shows trunks were not re-pushed.", nil},
	mDIDs: {"sip_dids", Gauge, "{did}",
		[]string{LabelConsumer},
		"DIDs owned by each consumer, read at scrape time (every configured consumer has a series).", nil},
	mBuildInfo: {"gossip_build_info", Gauge, "{info}",
		[]string{LabelVersion, LabelGoVersion},
		"Always 1; the labels carry the running version and Go version (the only metric without a consumer label).", nil},
	mPanics: {"sip_panics_total", Counter, "{panic}",
		[]string{LabelConsumer, LabelComponent},
		"Panics recovered in a per-call goroutine (component session, dialog, media, rtp, ws, callbacks, recorder or inbound; the call ends with internal_error, or for callbacks and recorder only the event or recording is lost) or, with consumer none, on a goroutine that serves no single call (component sip: that request gets 500 or that datagram is dropped; inbound: the new call gets 500; trunks: the probe counts as an error; register: the attempt fails and is retried; recovery: that BYE counts as failed; uploader: the attempt counts as failed and is retried, or given up at the maximum spool age).", nil},
	mHTTPConnsRefused: {"sip_http_connections_refused_total", Counter, "{connection}",
		[]string{LabelConsumer, LabelComponent, LabelReason},
		"Connections the control or ops HTTP server (component control or ops) closed at accept because they would exceed a cap: reason per_ip (GOSSIP_HTTP_MAX_CONNS_PER_IP) or total (GOSSIP_HTTP_MAX_CONNS); consumer is always none. A steady per_ip rate is often consumers behind one NAT address sharing the per-IP cap.", nil},
	mPostDialDelay: {"sip_post_dial_delay_seconds", Histogram, "s",
		[]string{LabelConsumer, LabelTrunk},
		"Outbound calls: time from sending the INVITE to the first 180 or 183 (post-dial delay), once per call that rang.", postDialBuckets},
	mAnswerDelay: {"sip_answer_delay_seconds", Histogram, "s",
		[]string{LabelConsumer, LabelDirection, LabelTrunk},
		"Time from the INVITE to the answer (outbound: 2xx received; inbound: our 200 sent), once per answered call.", answerBuckets},
	mSetupToFirstAudio: {"sip_setup_to_first_audio_seconds", Histogram, "s",
		[]string{LabelConsumer, LabelDirection, LabelTrunk},
		"Time from the INVITE to the first trunk audio frame sent on the consumer's media socket, once per call.", answerBuckets},
	mMediaWSConnect: {"sip_media_ws_connect_seconds", Histogram, "s",
		[]string{LabelConsumer, LabelResult},
		"Time to open the consumer's media WebSocket (dial and upgrade), each dial including reconnects; result ok or failed.", wsConnectBuckets},
	mCallRTPLossRatio: {"sip_call_rtp_loss_ratio", Histogram, "1",
		[]string{LabelConsumer, LabelDirection, LabelTrunk},
		"Per-call RTP receive loss, lost / (received + lost), recorded at the end of answered calls with at least 50 expected packets.", lossRatioBuckets},
	mCallRTPMaxJitter: {"sip_call_rtp_max_jitter_seconds", Histogram, "s",
		[]string{LabelConsumer, LabelDirection, LabelTrunk},
		"Per-call maximum RTP interarrival jitter, recorded at the end of answered calls that had a jitter sample.", jitterBuckets},
	mCallMediaWSLosses: {"sip_call_media_ws_losses", Histogram, "{loss}",
		[]string{LabelConsumer, LabelDirection},
		"Media WebSocket losses during a call, recorded at the end of answered calls (0 for a call whose socket never dropped).", wsLossBuckets},
	mCallbackAttempts: {"sip_callback_attempts", Histogram, "{attempt}",
		[]string{LabelConsumer, LabelEvent, LabelOutcome},
		"Delivery attempts per callback, recorded at its final outcome (delivered or dropped).", attemptBuckets},
	mCallbackAttemptSeconds: {"sip_callback_attempt_seconds", Histogram, "s",
		[]string{LabelConsumer, LabelEvent, LabelResult},
		"Duration of each callback delivery attempt against the consumer's endpoint; result ok (2xx) or failed.", latencyBuckets},
	mInboundOfferSeconds: {"sip_inbound_offer_seconds", Histogram, "s",
		[]string{LabelConsumer, LabelOutcome},
		"Inbound offer response time, from the first send to its result (outcome answered, invalid, refused, timeout or error).", offerBuckets},
	mRecordingUploadSeconds: {"sip_recording_upload_seconds", Histogram, "s",
		[]string{LabelConsumer, LabelResult},
		"Duration of each recording upload attempt; result ok or failed.", uploadBuckets},
	mRecordingSizeBytes: {"sip_recording_size_bytes", Histogram, "By",
		[]string{LabelConsumer},
		"Size of each recording stored in object storage.", sizeBuckets},
	mTrunkProbes: {"sip_trunk_probes_total", Counter, "{probe}",
		[]string{LabelConsumer, LabelTrunk, LabelResult},
		"OPTIONS health probes sent to trunks, scheduled or manual, by result (ok, timeout, rejected, error).", nil},
	mTrunkProbeSeconds: {"sip_trunk_probe_seconds", Histogram, "s",
		[]string{LabelConsumer, LabelTrunk},
		"Round trip of OPTIONS health probes answered ok.", probeBuckets},
	mChannelLimit: {"sip_channel_limit", Gauge, "{channel}",
		[]string{LabelConsumer, LabelLimit},
		"Configured channel quotas: each consumer's reserved and max channels, and the process-wide global limit (consumer none, limit global).", nil},
	mProcessStartTime: {"gossip_process_start_time_seconds", Gauge, "s",
		[]string{LabelConsumer},
		"Process start time as seconds since the Unix epoch (consumer is always none; the OTLP counterpart of process_start_time_seconds).", nil},
	mProcessOpenFDs: {"gossip_process_open_fds", Gauge, "{fd}",
		[]string{LabelConsumer},
		"Open file descriptors, read at collection time (consumer is always none).", nil},
	mProcessMaxFDs: {"gossip_process_max_fds", Gauge, "{fd}",
		[]string{LabelConsumer},
		"Maximum open file descriptors (RLIMIT_NOFILE soft limit), read at collection time (consumer is always none).", nil},
	mGoGoroutines: {"gossip_go_goroutines", Gauge, "{goroutine}",
		[]string{LabelConsumer},
		"Goroutines, read at collection time (consumer is always none).", nil},
	mGoMemoryHeap: {"gossip_go_memory_heap_bytes", Gauge, "By",
		[]string{LabelConsumer},
		"Go heap memory in use (objects and unused spans), read at collection time (consumer is always none).", nil},
	mOTelExported: {"gossip_otel_exported_total", ObservedCounter, "{item}",
		[]string{LabelConsumer, LabelComponent},
		"Spans, log records and metric data points the OTLP endpoint accepted (component traces, logs or metrics; consumer is always none). Exists only while OTLP export is on.", nil},
	mOTelDropped: {"gossip_otel_dropped_total", ObservedCounter, "{item}",
		[]string{LabelConsumer, LabelComponent, LabelReason},
		"Telemetry items lost before reaching the OTLP endpoint, by reason (queue_full, export_failed, shutdown; consumer is always none). Exists only while OTLP export is on.", nil},
	mOTelExportFailures: {"gossip_otel_export_failures_total", ObservedCounter, "{request}",
		[]string{LabelConsumer, LabelComponent, LabelReason},
		"OTLP export requests that failed after the exporter's retries, by reason (timeout, rejected for a 4xx other than 429, unavailable for 429, 5xx or a connection error, other; consumer is always none). Exists only while OTLP export is on.", nil},
	mOTelQueueItems: {"gossip_otel_queue_items", Gauge, "{item}",
		[]string{LabelConsumer, LabelComponent},
		"Spans or log records waiting in the OTLP batcher (component traces or logs; consumer is always none). Exists only while OTLP export is on.", nil},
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
