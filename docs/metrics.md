# Metrics

<!-- Generated from internal/telemetry/table.go. Do not edit by hand:
     go test ./internal/telemetry -run TestManifest -update -->

Served in Prometheus text format at `GET /metrics` on the ops address. Every metric except `gossip_build_info` carries a `consumer` label; samples that belong to no consumer use `none`, samples whose consumer could not be determined use `unknown`. A `trunk` label is the consumer-chosen trunk id (`none` when there is no trunk); it is bounded by `MAX_TRUNKS` per consumer (default 50) and appears only on trunk-level (state, registration, probes), INVITE, final-response, RTP packet/jitter, call-setup (post-dial, answer, first audio) and per-call media-summary (loss, jitter) families. Histograms are exposed with the usual `_bucket`, `_sum` and `_count` series. The `gossip_otel_*` families exist only while OTLP export is on.

With `OTEL_ENABLED=true` the same metrics are also sent over OTLP. The **OTLP name** column is the name Grafana Cloud Mimir gives each one, computed with `prometheus/otlptranslator` and Mimir's default `UnderscoreEscapingWithSuffixes` strategy (`telemetry.OTLPName`); GosSIP keeps it equal to the Prometheus name, and a test fails on any difference. Label names are the same on both paths. Mimir adds `service_name`, `deployment_environment`, `job`, `instance` to every series it receives over OTLP: `service_name` and `deployment_environment` are the promoted resource attributes, `job` equals `service_name` and `instance` is `service.instance.id` (the boot id, new at every start). The Prometheus `go_*` and `process_*` collectors do not reach OTLP; `gossip_process_*` and `gossip_go_*` carry the same figures on both paths. Histograms arrive as classic histograms (`_bucket`, `_sum`, `_count`); a histogram sample recorded inside a sampled call carries the trace id as an exemplar over OTLP (the Prometheus page shows no exemplars).

| Name | OTLP name (Mimir) | Type | Unit | Labels | Help |
|---|---|---|---|---|---|
| `sip_calls_active` | `sip_calls_active` | gauge | `{call}` | `consumer`, `direction` | Calls currently in progress (from INVITE to teardown). |
| `sip_invites_total` | `sip_invites_total` | counter | `{invite}` | `consumer`, `direction`, `trunk`, `result` | INVITEs sent (outbound) or received (inbound), counted once at their outcome (answered, a call status, or an inbound refusal such as no_trunk); trunk is the trunk id, none for an inbound INVITE that matched no DID on a trunk. Outbound requests refused before an INVITE is sent are in sip_limit_refusals_total. |
| `sip_final_responses_total` | `sip_final_responses_total` | counter | `{response}` | `consumer`, `direction`, `trunk`, `code` | Final responses to INVITEs, by status code: direction outbound counts the responses the trunk sent to our INVITEs (carrier view), inbound the responses the edge sent to the trunk's INVITEs (our refusals and answers). A 2xx counts as 200; codes outside 100-699 are other. |
| `sip_codec_rejections_total` | `sip_codec_rejections_total` | counter | `{call}` | `consumer`, `direction` | Calls refused because the peer offered no G.711 codec (488). |
| `sip_inbound_offer_timeouts_total` | `sip_inbound_offer_timeouts_total` | counter | `{call}` | `consumer` | Inbound offers the consumer did not answer within the budget. |
| `sip_trunk_up` | `sip_trunk_up` | gauge | `{state}` | `consumer`, `trunk` | 1 if the trunk's last health probe succeeded, 0 otherwise. |
| `sip_register_failures_total` | `sip_register_failures_total` | counter | `{failure}` | `consumer`, `trunk`, `reason` | Failed REGISTER attempts, by reason. |
| `sip_rtp_packets_received_total` | `sip_rtp_packets_received_total` | counter | `{packet}` | `consumer`, `trunk` | RTP packets accepted from trunks. |
| `sip_rtp_packets_sent_total` | `sip_rtp_packets_sent_total` | counter | `{packet}` | `consumer`, `trunk` | RTP packets sent to trunks. |
| `sip_rtp_packets_lost_total` | `sip_rtp_packets_lost_total` | counter | `{packet}` | `consumer`, `trunk` | RTP packets lost on receive (RFC 3550 cumulative loss). |
| `sip_rtp_jitter_seconds` | `sip_rtp_jitter_seconds` | histogram | `s` | `consumer`, `trunk` | RTP interarrival jitter samples (RFC 3550). |
| `sip_rtp_foreign_drops_total` | `sip_rtp_foreign_drops_total` | counter | `{packet}` | `consumer` | RTP packets dropped because they came from a source latching refused. |
| `sip_rtp_dtmf_foreign_ssrc_drops_total` | `sip_rtp_dtmf_foreign_ssrc_drops_total` | counter | `{packet}` | `consumer` | RFC 4733 telephone-event packets from the latched source dropped because their SSRC was not the call's audio SSRC (also in sip_rtp_foreign_drops_total); a steady rate means a gateway that sends DTMF as a separate RTP stream, whose digits are lost. |
| `sip_rtp_invalid_drops_total` | `sip_rtp_invalid_drops_total` | counter | `{packet}` | `consumer` | Packets on an RTP port dropped as invalid (not RTP, unknown payload type or size). |
| `sip_rtp_underruns_total` | `sip_rtp_underruns_total` | counter | `{frame}` | `consumer` | Silence frames played for lack of audio (jitter buffer underruns). |
| `sip_media_ws_dropped_frames_total` | `sip_media_ws_dropped_frames_total` | counter | `{frame}` | `consumer`, `direction` | Media frames dropped (to_consumer: full WebSocket send queue, or no socket while reconnecting; to_trunk: full play-out queue). |
| `sip_media_ws_invalid_frames_total` | `sip_media_ws_invalid_frames_total` | counter | `{frame}` | `consumer`, `reason` | Frames from the consumer's media WebSocket dropped as invalid. |
| `sip_media_ws_reconnects_total` | `sip_media_ws_reconnects_total` | counter | `{reconnect}` | `consumer`, `result` | Media WebSocket reconnects after a mid-call drop (result: ok when a resumed socket is alive, or failed when the reconnect window passed without one). |
| `sip_recording_uploads_total` | `sip_recording_uploads_total` | counter | `{upload}` | `consumer` | Recordings uploaded to object storage. |
| `sip_recording_upload_failures_total` | `sip_recording_upload_failures_total` | counter | `{failure}` | `consumer` | Failed recording upload attempts (the file stays in the spool). |
| `sip_recording_give_ups_total` | `sip_recording_give_ups_total` | counter | `{recording}` | `consumer` | Recordings given up (upload failing for the maximum spool age, audio lost, or not queued); a recording callback with status failed is sent. |
| `sip_recording_truncated_total` | `sip_recording_truncated_total` | counter | `{recording}` | `consumer` | Recordings uploaded truncated: a spool write failed (disk full, I/O error), or the process stopped mid-call and the file was repaired at the next start, and only the audio written until then was uploaded; the recording callback has truncated: true. |
| `sip_recording_spool_files` | `sip_recording_spool_files` | gauge | `{file}` | `consumer` | Recordings waiting in the local spool (consumer is always none: one total for the process). |
| `sip_recording_spool_bytes` | `sip_recording_spool_bytes` | gauge | `By` | `consumer` | Bytes of recordings waiting in the local spool (consumer is always none: one total for the process). |
| `sip_unknown_source_drops_total` | `sip_unknown_source_drops_total` | counter | `{packet}` | `consumer`, `transport`, `reason` | SIP packets or connections dropped by the source filter (consumer is always none; reason unknown_source, rate_limited, too_many_connections, stray_response or too_large). |
| `sip_parse_errors_total` | `sip_parse_errors_total` | counter | `{message}` | `consumer` | SIP messages from allowed sources that could not be parsed (consumer is always none). Each is logged without its content, at most a few lines a second (ADR 0040). |
| `sip_callbacks_delivered_total` | `sip_callbacks_delivered_total` | counter | `{callback}` | `consumer`, `event` | Callbacks the consumer acknowledged with 2xx. |
| `sip_callback_delivery_seconds` | `sip_callback_delivery_seconds` | histogram | `s` | `consumer`, `event` | Time from queueing a callback to its successful delivery, retries included. |
| `sip_callbacks_retried_total` | `sip_callbacks_retried_total` | counter | `{attempt}` | `consumer`, `event`, `reason` | Callback attempts that failed and will be retried. |
| `sip_callbacks_dropped_total` | `sip_callbacks_dropped_total` | counter | `{callback}` | `consumer`, `event`, `reason` | Callbacks abandoned without delivery. |
| `sip_control_requests_total` | `sip_control_requests_total` | counter | `{request}` | `consumer`, `route`, `method`, `code` | Control API requests, by route pattern and HTTP status. |
| `sip_control_request_seconds` | `sip_control_request_seconds` | histogram | `s` | `consumer`, `route`, `method` | Control API request latency. |
| `sip_control_auth_failures_total` | `sip_control_auth_failures_total` | counter | `{request}` | `consumer`, `reason` | Control API requests refused by authentication or signature checks. |
| `sip_control_idempotency_hits_total` | `sip_control_idempotency_hits_total` | counter | `{request}` | `consumer`, `outcome` | Dials that reused an Idempotency-Key (replayed, body_mismatch, in_progress) or named another process in X-Gossip-Expected-Boot-Id (boot_id_mismatch). |
| `sip_limit_refusals_total` | `sip_limit_refusals_total` | counter | `{call}` | `consumer`, `limit` | Outbound calls refused before an INVITE was sent, and inbound INVITEs refused, by a quota or capacity limit (consumer_channels, consumer_cps, trunk_channels, trunk_cps, global_channels, rtp_ports, system_resources; inbound only: inbound_trunk_cps, inbound_unconfirmed_trunk, inbound_unconfirmed_consumer), or outbound because the trunk is down after failed OPTIONS probes (trunk_down). |
| `sip_did_puts_total` | `sip_did_puts_total` | counter | `{request}` | `consumer`, `result` | PUT /v1/dids/{number} requests, by result (created, replaced, owned_by_other, trunk_not_found, invalid, limit_reached, not_allowed: outside the consumer's GOSSIP_CONSUMER_<ID>_DID_PREFIXES); a rising owned_by_other rate suggests number enumeration. |
| `sip_drain_state` | `sip_drain_state` | gauge | `{state}` | `consumer` | 1 while the process is draining, 0 while serving (consumer is always none). |
| `sip_calls_ended_total` | `sip_calls_ended_total` | counter | `{call}` | `consumer`, `direction`, `status`, `reason` | Calls ended, counted exactly once per call id (failures before any 1xx included), by final status and reason (none when the status has no reason). |
| `sip_registration_state` | `sip_registration_state` | gauge | `{state}` | `consumer`, `trunk` | REGISTER state of each trunk with registration enabled, read at scrape time: 0 failed, 1 registering, 2 registered. Trunks without registration have no series. |
| `sip_trunks` | `sip_trunks` | gauge | `{trunk}` | `consumer`, `state` | Trunks pushed by each consumer, by health state (up, down, unknown), read at scrape time. Every configured consumer always has the three series, so a drop of the sum (for example to 0 after a restart) shows trunks were not re-pushed. |
| `sip_dids` | `sip_dids` | gauge | `{did}` | `consumer` | DIDs owned by each consumer, read at scrape time (every configured consumer has a series). |
| `gossip_build_info` | `gossip_build_info` | gauge | `{info}` | `version`, `go_version` | Always 1; the labels carry the running version and Go version (the only metric without a consumer label). |
| `sip_panics_total` | `sip_panics_total` | counter | `{panic}` | `consumer`, `component` | Panics recovered in a per-call goroutine (component session, dialog, media, rtp, ws, callbacks, recorder or inbound; the call ends with internal_error, or for callbacks and recorder only the event or recording is lost) or, with consumer none, on a goroutine that serves no single call (component sip: that request gets 500 or that datagram is dropped; inbound: the new call gets 500; trunks: the probe counts as an error; register: the attempt fails and is retried; recovery: that BYE counts as failed; uploader: the attempt counts as failed and is retried, or given up at the maximum spool age). |
| `sip_http_connections_refused_total` | `sip_http_connections_refused_total` | counter | `{connection}` | `consumer`, `component`, `reason` | Connections the control or ops HTTP server (component control or ops) closed at accept because they would exceed a cap: reason per_ip (GOSSIP_HTTP_MAX_CONNS_PER_IP) or total (GOSSIP_HTTP_MAX_CONNS); consumer is always none. A steady per_ip rate is often consumers behind one NAT address sharing the per-IP cap. |
| `sip_post_dial_delay_seconds` | `sip_post_dial_delay_seconds` | histogram | `s` | `consumer`, `trunk` | Outbound calls: time from sending the INVITE to the first 180 or 183 (post-dial delay), once per call that rang. |
| `sip_answer_delay_seconds` | `sip_answer_delay_seconds` | histogram | `s` | `consumer`, `direction`, `trunk` | Time from the INVITE to the answer (outbound: 2xx received; inbound: our 200 sent), once per answered call. |
| `sip_setup_to_first_audio_seconds` | `sip_setup_to_first_audio_seconds` | histogram | `s` | `consumer`, `direction`, `trunk` | Time from the INVITE to the first trunk audio frame sent on the consumer's media socket, once per call. |
| `sip_media_ws_connect_seconds` | `sip_media_ws_connect_seconds` | histogram | `s` | `consumer`, `result` | Time to open the consumer's media WebSocket (dial and upgrade), each dial including reconnects; result ok or failed. |
| `sip_call_rtp_loss_ratio` | `sip_call_rtp_loss_ratio` | histogram | `1` | `consumer`, `direction`, `trunk` | Per-call RTP receive loss, lost / (received + lost), recorded at the end of answered calls with at least 50 expected packets. |
| `sip_call_rtp_max_jitter_seconds` | `sip_call_rtp_max_jitter_seconds` | histogram | `s` | `consumer`, `direction`, `trunk` | Per-call maximum RTP interarrival jitter, recorded at the end of answered calls that had a jitter sample. |
| `sip_call_media_ws_losses` | `sip_call_media_ws_losses` | histogram | `{loss}` | `consumer`, `direction` | Media WebSocket losses during a call, recorded at the end of answered calls (0 for a call whose socket never dropped). |
| `sip_callback_attempts` | `sip_callback_attempts` | histogram | `{attempt}` | `consumer`, `event`, `outcome` | Delivery attempts per callback, recorded at its final outcome (delivered or dropped). |
| `sip_callback_attempt_seconds` | `sip_callback_attempt_seconds` | histogram | `s` | `consumer`, `event`, `result` | Duration of each callback delivery attempt against the consumer's endpoint; result ok (2xx) or failed. |
| `sip_inbound_offer_seconds` | `sip_inbound_offer_seconds` | histogram | `s` | `consumer`, `outcome` | Inbound offer response time, from the first send to its result (outcome answered, invalid, refused, timeout or error). |
| `sip_recording_upload_seconds` | `sip_recording_upload_seconds` | histogram | `s` | `consumer`, `result` | Duration of each recording upload attempt; result ok or failed. |
| `sip_recording_size_bytes` | `sip_recording_size_bytes` | histogram | `By` | `consumer` | Size of each recording stored in object storage. |
| `sip_trunk_probes_total` | `sip_trunk_probes_total` | counter | `{probe}` | `consumer`, `trunk`, `result` | OPTIONS health probes sent to trunks, scheduled or manual, by result (ok, timeout, rejected, error). |
| `sip_trunk_probe_seconds` | `sip_trunk_probe_seconds` | histogram | `s` | `consumer`, `trunk` | Round trip of OPTIONS health probes answered ok. |
| `sip_channel_limit` | `sip_channel_limit` | gauge | `{channel}` | `consumer`, `limit` | Configured channel quotas: each consumer's reserved and max channels, and the process-wide global limit (consumer none, limit global). |
| `gossip_process_start_time_seconds` | `gossip_process_start_time_seconds` | gauge | `s` | `consumer` | Process start time as seconds since the Unix epoch (consumer is always none; the OTLP counterpart of process_start_time_seconds). |
| `gossip_process_open_fds` | `gossip_process_open_fds` | gauge | `{fd}` | `consumer` | Open file descriptors, read at collection time (consumer is always none). |
| `gossip_process_max_fds` | `gossip_process_max_fds` | gauge | `{fd}` | `consumer` | Maximum open file descriptors (RLIMIT_NOFILE soft limit), read at collection time (consumer is always none). |
| `gossip_go_goroutines` | `gossip_go_goroutines` | gauge | `{goroutine}` | `consumer` | Goroutines, read at collection time (consumer is always none). |
| `gossip_go_memory_heap_bytes` | `gossip_go_memory_heap_bytes` | gauge | `By` | `consumer` | Go heap memory in use (objects and unused spans), read at collection time (consumer is always none). |
| `gossip_otel_exported_total` | `gossip_otel_exported_total` | counter | `{item}` | `consumer`, `component` | Spans, log records and metric data points the OTLP endpoint accepted (component traces, logs or metrics; consumer is always none). Exists only while OTLP export is on. |
| `gossip_otel_dropped_total` | `gossip_otel_dropped_total` | counter | `{item}` | `consumer`, `component`, `reason` | Telemetry items lost before reaching the OTLP endpoint, by reason (queue_full, export_failed, shutdown; consumer is always none). Exists only while OTLP export is on. |
| `gossip_otel_export_failures_total` | `gossip_otel_export_failures_total` | counter | `{request}` | `consumer`, `component`, `reason` | OTLP export requests that failed after the exporter's retries, by reason (timeout, rejected for a 4xx other than 429, unavailable for 429, 5xx or a connection error, other; consumer is always none). Exists only while OTLP export is on. |
| `gossip_otel_queue_items` | `gossip_otel_queue_items` | gauge | `{item}` | `consumer`, `component` | Spans or log records waiting in the OTLP batcher (component traces or logs; consumer is always none). Exists only while OTLP export is on. |

## Histogram buckets

| Name | Unit | Upper bounds |
|---|---|---|
| `sip_rtp_jitter_seconds` | `s` | 0.001, 0.0025, 0.005, 0.01, 0.02, 0.03, 0.05, 0.06, 0.08, 0.12, 0.2 |
| `sip_callback_delivery_seconds` | `s` | 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 300 |
| `sip_control_request_seconds` | `s` | 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10 |
| `sip_post_dial_delay_seconds` | `s` | 0.25, 0.5, 1, 2, 3, 4, 6, 8, 12, 20, 30 |
| `sip_answer_delay_seconds` | `s` | 1, 2, 3, 5, 8, 12, 20, 30, 45, 60, 90, 120 |
| `sip_setup_to_first_audio_seconds` | `s` | 1, 2, 3, 5, 8, 12, 20, 30, 45, 60, 90, 120 |
| `sip_media_ws_connect_seconds` | `s` | 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 3 |
| `sip_call_rtp_loss_ratio` | `1` | 0.001, 0.0025, 0.005, 0.01, 0.02, 0.03, 0.05, 0.1, 0.2, 0.5 |
| `sip_call_rtp_max_jitter_seconds` | `s` | 0.001, 0.0025, 0.005, 0.01, 0.02, 0.03, 0.05, 0.06, 0.08, 0.12, 0.2 |
| `sip_call_media_ws_losses` | `{loss}` | 0, 1, 2, 3, 5, 10 |
| `sip_callback_attempts` | `{attempt}` | 1, 2, 3, 4, 6, 8, 12, 16, 24 |
| `sip_callback_attempt_seconds` | `s` | 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10 |
| `sip_inbound_offer_seconds` | `s` | 0.05, 0.1, 0.25, 0.5, 0.75, 1, 1.5, 2, 3, 4, 6 |
| `sip_recording_upload_seconds` | `s` | 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300 |
| `sip_recording_size_bytes` | `By` | 65536, 262144, 1048576, 4194304, 16777216, 67108864, 268435456, 1073741824 |
| `sip_trunk_probe_seconds` | `s` | 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 4 |
