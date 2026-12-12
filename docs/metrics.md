# Metrics

<!-- Generated from internal/telemetry/table.go. Do not edit by hand:
     go test ./internal/telemetry -run TestManifest -update -->

Served in Prometheus text format at `GET /metrics` on the ops address. Every metric except `gossip_build_info` carries a `consumer` label; samples that belong to no consumer use `none`, samples whose consumer could not be determined use `unknown`. A `trunk` label is the consumer-chosen trunk id (`none` when there is no trunk); it is bounded by `MAX_TRUNKS` per consumer (default 50) and appears only on trunk-level, INVITE, final-response and RTP packet/jitter families. Histograms are exposed with the usual `_bucket`, `_sum` and `_count` series.

| Name | Type | Unit | Labels | Help |
|---|---|---|---|---|
| `sip_calls_active` | gauge | `{call}` | `consumer`, `direction` | Calls currently in progress (from INVITE to teardown). |
| `sip_invites_total` | counter | `{invite}` | `consumer`, `direction`, `trunk`, `result` | INVITEs sent (outbound) or received (inbound), counted once at their outcome (answered, a call status, or an inbound refusal such as no_trunk); trunk is the trunk id, none for an inbound INVITE that matched no DID on a trunk. Outbound requests refused before an INVITE is sent are in sip_limit_refusals_total. |
| `sip_final_responses_total` | counter | `{response}` | `consumer`, `direction`, `trunk`, `code` | Final responses to INVITEs, by status code: direction outbound counts the responses the trunk sent to our INVITEs (carrier view), inbound the responses the edge sent to the trunk's INVITEs (our refusals and answers). A 2xx counts as 200; codes outside 100-699 are other. |
| `sip_codec_rejections_total` | counter | `{call}` | `consumer`, `direction` | Calls refused because the peer offered no G.711 codec (488). |
| `sip_inbound_offer_timeouts_total` | counter | `{call}` | `consumer` | Inbound offers the consumer did not answer within the budget. |
| `sip_trunk_up` | gauge | `1` | `consumer`, `trunk` | 1 if the trunk's last health probe succeeded, 0 otherwise. |
| `sip_register_failures_total` | counter | `{failure}` | `consumer`, `trunk`, `reason` | Failed REGISTER attempts, by reason. |
| `sip_rtp_packets_received_total` | counter | `{packet}` | `consumer`, `trunk` | RTP packets accepted from trunks. |
| `sip_rtp_packets_sent_total` | counter | `{packet}` | `consumer`, `trunk` | RTP packets sent to trunks. |
| `sip_rtp_packets_lost_total` | counter | `{packet}` | `consumer`, `trunk` | RTP packets lost on receive (RFC 3550 cumulative loss). |
| `sip_rtp_jitter_seconds` | histogram | `s` | `consumer`, `trunk` | RTP interarrival jitter samples (RFC 3550). |
| `sip_rtp_foreign_drops_total` | counter | `{packet}` | `consumer` | RTP packets dropped because they came from a source latching refused. |
| `sip_rtp_invalid_drops_total` | counter | `{packet}` | `consumer` | Packets on an RTP port dropped as invalid (not RTP, unknown payload type or size). |
| `sip_rtp_underruns_total` | counter | `{frame}` | `consumer` | Silence frames played for lack of audio (jitter buffer underruns). |
| `sip_media_ws_dropped_frames_total` | counter | `{frame}` | `consumer`, `direction` | Media frames dropped (to_consumer: full WebSocket send queue, or no socket while reconnecting; to_trunk: full play-out queue). |
| `sip_media_ws_invalid_frames_total` | counter | `{frame}` | `consumer`, `reason` | Frames from the consumer's media WebSocket dropped as invalid. |
| `sip_media_ws_reconnects_total` | counter | `{reconnect}` | `consumer`, `result` | Media WebSocket reconnects after a mid-call drop (result: ok when a resumed socket is alive, or failed when the reconnect window passed without one). |
| `sip_recording_uploads_total` | counter | `{upload}` | `consumer` | Recordings uploaded to object storage. |
| `sip_recording_upload_failures_total` | counter | `{failure}` | `consumer` | Failed recording upload attempts (the file stays in the spool). |
| `sip_recording_give_ups_total` | counter | `{recording}` | `consumer` | Recordings given up (upload failing for the maximum spool age, audio lost, or not queued); a recording callback with status failed is sent. |
| `sip_recording_truncated_total` | counter | `{recording}` | `consumer` | Recordings uploaded truncated: a spool write failed (disk full, I/O error), or the process stopped mid-call and the file was repaired at the next start, and only the audio written until then was uploaded; the recording callback has truncated: true. |
| `sip_recording_spool_files` | gauge | `{file}` | `consumer` | Recordings waiting in the local spool (consumer is always none: one total for the process). |
| `sip_recording_spool_bytes` | gauge | `By` | `consumer` | Bytes of recordings waiting in the local spool (consumer is always none: one total for the process). |
| `sip_unknown_source_drops_total` | counter | `{packet}` | `consumer`, `transport`, `reason` | SIP packets or connections dropped by the source filter (consumer is always none; reason unknown_source, rate_limited or too_many_connections). |
| `sip_callbacks_delivered_total` | counter | `{callback}` | `consumer`, `event` | Callbacks the consumer acknowledged with 2xx. |
| `sip_callback_delivery_seconds` | histogram | `s` | `consumer`, `event` | Time from queueing a callback to its successful delivery, retries included. |
| `sip_callbacks_retried_total` | counter | `{attempt}` | `consumer`, `event`, `reason` | Callback attempts that failed and will be retried. |
| `sip_callbacks_dropped_total` | counter | `{callback}` | `consumer`, `event`, `reason` | Callbacks abandoned without delivery. |
| `sip_control_requests_total` | counter | `{request}` | `consumer`, `route`, `method`, `code` | Control API requests, by route pattern and HTTP status. |
| `sip_control_request_seconds` | histogram | `s` | `consumer`, `route`, `method` | Control API request latency. |
| `sip_control_auth_failures_total` | counter | `{request}` | `consumer`, `reason` | Control API requests refused by authentication or signature checks. |
| `sip_control_idempotency_hits_total` | counter | `{request}` | `consumer`, `outcome` | Requests that reused an Idempotency-Key (replayed, conflict, in_progress). |
| `sip_limit_refusals_total` | counter | `{call}` | `consumer`, `limit` | Outbound calls refused before an INVITE was sent, and inbound INVITEs refused, by a quota or capacity limit (consumer_channels, consumer_cps, trunk_channels, trunk_cps, global_channels), or outbound because the trunk is down after failed OPTIONS probes (trunk_down). |
| `sip_did_puts_total` | counter | `{request}` | `consumer`, `result` | PUT /v1/dids/{number} requests, by result (created, replaced, owned_by_other, trunk_not_found, invalid, limit_reached); a rising owned_by_other rate suggests number enumeration. |
| `sip_drain_state` | gauge | `1` | `consumer` | 1 while the process is draining, 0 while serving (consumer is always none). |
| `sip_calls_ended_total` | counter | `{call}` | `consumer`, `direction`, `status`, `reason` | Calls ended, counted exactly once per call id (failures before any 1xx included), by final status and reason (none when the status has no reason). |
| `sip_registration_state` | gauge | `1` | `consumer`, `trunk` | REGISTER state of each trunk with registration enabled, read at scrape time: 0 failed, 1 registering, 2 registered. Trunks without registration have no series. |
| `sip_trunks` | gauge | `{trunk}` | `consumer`, `state` | Trunks pushed by each consumer, by health state (up, down, unknown), read at scrape time. Every configured consumer always has the three series, so a drop of the sum (for example to 0 after a restart) shows trunks were not re-pushed. |
| `sip_dids` | gauge | `{did}` | `consumer` | DIDs owned by each consumer, read at scrape time (every configured consumer has a series). |
| `gossip_build_info` | gauge | `1` | `version`, `go_version` | Always 1; the labels carry the running version and Go version (the only metric without a consumer label). |
| `sip_panics_total` | counter | `{panic}` | `consumer`, `component` | Panics recovered in a per-call goroutine (component session, dialog, media, rtp, ws, callbacks, recorder or inbound); the call ends with internal_error, or for callbacks and recorder only the event or recording is lost. |

## Histogram buckets

| Name | Unit | Upper bounds |
|---|---|---|
| `sip_rtp_jitter_seconds` | `s` | 0.001, 0.0025, 0.005, 0.01, 0.02, 0.03, 0.05, 0.06, 0.08, 0.12, 0.2 |
| `sip_callback_delivery_seconds` | `s` | 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 300 |
| `sip_control_request_seconds` | `s` | 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10 |
