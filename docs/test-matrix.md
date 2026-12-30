# Test coverage matrix

This file maps every requirement of the brief (§3 phases 1–3, both §4 tables, the §6 e2e
list) and the security guards to the tests that prove it.

**Level** says how the proof runs:

- **e2e** — the whole edge (`internal/app`) in-process, talking to the simulated trunk
  (`test/simtrunk`) over real UDP or TCP on loopback and to fake consumers
  (`test/fakeconsumer`) over real HTTP and WebSocket. The fake consumers verify every
  signature and validate every callback, offer and media frame against the schemas in
  `api/`, and the control client checks every response against `api/openapi.yaml`. So every
  e2e test is also a contract test.
- **smoke** — the built `cmd/gossip` binary as a separate process with an environment
  configuration, driven from outside by the simulated trunk and fake consumers
  (`test/smoke`, build tag `smoke`, `make smoke`; not in the default suite because it builds
  the binaries). It proves what only the real `main` shows: exit codes, signals, logs and
  the configuration path.
- **int** — in-process integration: several real packages wired together, usually with real
  sockets, but not the whole app.
- **unit** — one package, fakes and fake clocks.

Test names are `file:TestName[/subtest]`. Paths are relative to the repository root. In
the e2e suite, timeouts are shortened (no-RTP 2–3 s instead of 30 s, dial response 2 s
instead of 4 s, OPTIONS probe every 100 ms); the defaults are checked in
`internal/config/config_test.go:TestLoadDefaults`.

## Phase 1 — outbound

### Control API

| Requirement | Tests | Level |
|---|---|---|
| `POST /v1/calls` with to, from, trunk, stream URL, ring timeout, max duration, record, idempotency key | `test/e2e/calls_test.go:TestCalls/*` (all fields used across subtests), `test/e2e/calls_test.go:TestCalls/idempotent_replay`, `internal/control/calls_test.go:TestCreateCallValidation` | e2e, unit |
| 201 with call id on the first 1xx | every `mustDial` in e2e (ringing-only scripts return 201), `internal/session/dial_test.go:TestDialFirstResponse` | e2e, int |
| Typed error on a final failure before 1xx | `test/e2e/outcomes_test.go:TestFailureMapping/pre_*` | e2e |
| "not sent" after about 4 s with no response | `test/e2e/outcomes_test.go:TestFailureMapping/pre_no_response/udp` (checks the time budget) | e2e |
| Per-call callback URLs | `test/e2e/api_test.go:TestControlAPIMisc/url_allowlist`, `internal/callbacks/dispatcher_test.go:TestDispatcherURLResolution` | e2e, unit |
| `DELETE`: CANCEL before answer, BYE after, 404 when gone | `test/e2e/calls_test.go:TestCalls/delete_before_answer` (CANCEL with Reason, second DELETE 404), `TestCalls/delete_after_answer`, `TestCalls/crossed_200_on_delete` | e2e |
| `GET /v1/calls/{id}`: state, SIP status, Q.850, timings | `test/e2e/outcomes_test.go:TestFailureMapping` (GET after every outcome), `test/e2e/wire_test.go:TestEarlyMediaDropped` (state `ringing`), `internal/session/dial_test.go:TestViewTimings` | e2e, int |
| GET of an ended call | `test/e2e/outcomes_test.go:TestFailureMapping/*` (GET after hangup), `internal/session/ended_test.go:TestGetHonoursRetentionBetweenSweeps` | e2e, unit |
| `PUT/DELETE/GET /v1/trunks/{id}` | e2e `putTrunk` in every test, `test/e2e/ops_test.go:TestQuotaIsolation` (GET, list, DELETE across consumers), `test/e2e/inbound_test.go:TestInbound/did_ownership` (DELETE refused while DIDs use it), `internal/control/resources_test.go:TestTrunks`, `internal/trunks/registry_test.go` | e2e, unit |
| `POST /v1/trunks/{id}/check` (OPTIONS or one REGISTER) | `test/e2e/api_test.go:TestTrunkCheck/*` (OPTIONS ok, timeout ×3 → down, REGISTER ok and rejected, other consumer 404), `internal/trunks/prober_test.go:TestCheck*` | e2e, unit |
| `GET /v1/health`: boot id, drain state, trunk states | `test/e2e/api_test.go:TestHealthViews` (public, consumer, admin views, bad token 401, new boot id after restart), `test/e2e/ops_test.go:TestDrain` (draining), `test/e2e/ops_test.go:TestTrunkDown` (trunk down), `test/e2e/inbound_test.go:TestRegisterMode` (registration state), `internal/control/health_test.go:TestHealthViews` | e2e, unit |
| Handoff reserved: 501 for the owner, 404 for others | `test/e2e/api_test.go:TestControlAPIMisc/handoff_501`, `internal/control/calls_test.go:TestHandoff` | e2e, unit |
| Bearer auth on the control API | `test/e2e/api_test.go:TestHealthViews` (bad token), `internal/control/auth_test.go:TestAuth` | e2e, unit |

### SIP UAC

| Requirement | Tests | Level |
|---|---|---|
| IP auth | every e2e trunk (`trunkSpec`, mode `ip`) | e2e |
| Digest 401 and 407 | `test/e2e/calls_test.go:TestCalls/digest_success` (407 with qop), `TestCalls/digest_wrong_password_401`, `TestCalls/digest_wrong_password_407`, `internal/sip/dialog/uac_test.go:TestDigest`, `internal/sip/digest_fuzz_test.go:FuzzDigestChallenge` | e2e, int |
| UDP and TCP | UDP everywhere; TCP: `test/e2e/calls_test.go:TestCalls/completed_remote_bye_tcp_with_media`, `test/e2e/outcomes_test.go:TestFailureMapping/*/tcp` (7 rows), `test/e2e/wire_test.go:TestTrunkWireFormat` (one TCP trunk), `test/e2e/wire_test.go:TestReliableProvisionals/sim-tcp`, `test/e2e/guards_test.go:TestInboundTCP` | e2e |
| 100/180/183/200/ACK | every answered e2e call; `test/e2e/calls_test.go:TestCalls/crossed_200_on_delete` (ACK then BYE) | e2e |
| CANCEL → 487 | `test/e2e/calls_test.go:TestCalls/delete_before_answer`, `TestCalls/ring_timeout`, `TestCalls/ring_timeout_no_final_after_cancel`, `test/e2e/outcomes_test.go:TestFailureMapping/final_487*` | e2e |
| BYE both directions | `TestCalls/completed_remote_bye_tcp_with_media` (trunk BYE), `TestCalls/delete_after_answer` (our BYE) | e2e |
| RFC 4028 session timers, refreshed side | `test/e2e/calls_test.go:TestCalls/session_timer_refreshed_by_trunk`, `TestCalls/session_expired`, `internal/sip/dialog/indialog_test.go:TestSessionTimerRefreshed` | e2e, int |
| Answer re-INVITE/UPDATE with the same SDP | `test/e2e/calls_test.go:TestCalls/reinvite_hold_unhold_and_update` (200 to each, hold suspends the no-RTP timer, RTP resumes), `internal/sip/dialog/indialog_test.go:TestReInvite` (same SDP re-offered), `TestUpdate` | e2e, int |
| Decline 100rel unless required (PRACK when the trunk insists) | `test/e2e/wire_test.go:TestReliableProvisionals/sim`, `/sim-tcp` (INVITE never offers 100rel; two reliable 18x PRACKed; answer), `internal/sip/dialog/uac_test.go:TestReliableProvisionalPRACK` | e2e, int |
| Reason / Q.850 parsing | `test/e2e/outcomes_test.go:TestFailureMapping/*_q*`, `internal/sip/reason_test.go:TestParseReason`, `FuzzParseReason` | e2e, unit |
| Per-trunk number format (`e164_plus`, `e164_digits`, `national_0`, `national`) on the wire | `test/e2e/wire_test.go:TestTrunkWireFormat/*` (Request-URI, To and From users at the trunk; a foreign number gets `00`), `internal/sip/helpers_test.go:TestFormatNumber`, `TestParseNumber` | e2e, unit |
| Caller-ID header (`from`, `p_asserted_identity`, `p_preferred_identity`) on the wire | `test/e2e/wire_test.go:TestTrunkWireFormat/*` (PAI/PPI present with the caller only when asked), `internal/sip/helpers_test.go:TestSetCallerID` | e2e, unit |

### RTP

| Requirement | Tests | Level |
|---|---|---|
| Port allocation | `internal/rtp/ports_test.go:TestPortPool*`; e2e edges use distinct ranges | unit |
| Symmetric latching | `test/e2e/wire_test.go:TestRTPHijackIgnored`, `internal/rtp/stream_test.go:TestStreamLoopback` (NAT case latches by probation), `TestStreamEarlyMediaAndLatching`, `internal/rtp/latch_test.go`, `internal/rtp/latch_hijack_test.go` | e2e, int, unit |
| 40–60 ms adaptive jitter buffer towards the consumer | `internal/rtp/jitter_test.go:TestJitter*` | unit |
| Strict 20 ms paced sender towards the trunk | `internal/rtp/stream_test.go:TestStreamPacer`, `internal/rtp/pacer_test.go:TestFrameClock` | int, unit |
| Comfort silence on underrun | `internal/rtp/jitter_test.go:TestJitterUnderrunCounted`, `internal/media/playout_test.go:TestPlayoutRemainderPaddedWhenDry` | unit |
| RTCP basics | `test/e2e/wire_test.go:TestRTCP` (SR + SDES + BYE to RTP port + 1 from the RTP SSRC, with a reception report), `internal/rtp/stream_test.go:TestStreamRTCP`, `internal/rtp/rtcp_test.go` | e2e, int, unit |
| RFC 4733 receive → `dtmf` frames | `test/e2e/calls_test.go:TestCalls/dtmf_frames`, `internal/rtp/dtmf_test.go` | e2e, unit |
| 30 s no-RTP timeout after answer | `test/e2e/calls_test.go:TestCalls/media_timeout_silent_trunk`, `test/e2e/inbound_outcomes_test.go:TestInboundOutcomes/in_media_timeout`, `internal/media/bridge_test.go:TestBridgeMediaTimeout*` | e2e, unit |
| G.711 only, PCMA preferred, PCMU accepted (μ-law ↔ A-law by table) | `test/e2e/calls_test.go:TestCalls/completed_remote_bye_tcp_with_media` (PCMA), `test/e2e/wire_test.go:TestPCMUTrunk` (μ-law on the trunk, A-law frames to the consumer, levels checked both ways, GET codec `pcmu`), `internal/rtp/g711_test.go` | e2e, unit |
| No G.711 → 488 (offer) or `answer_unusable` (answer), and a metric | `test/e2e/calls_test.go:TestCalls/trunk_offers_no_g711`, `test/e2e/inbound_outcomes_test.go:TestInboundOutcomes/in_codec_reject` | e2e |
| Early media dropped, trust the 200 OK | `test/e2e/wire_test.go:TestEarlyMediaDropped` (183 + RTP for a second, no WebSocket and no answer until 200), `internal/rtp/stream_test.go:TestStreamEarlyMediaAndLatching` | e2e, int |

### Media WebSocket

| Requirement | Tests | Level |
|---|---|---|
| Open the stream URL on answer, `start` with call ids and format | every e2e stream (start frame validated by the schema), `test/e2e/wire_test.go:TestEarlyMediaDropped` (opens only after 200) | e2e |
| Relay both ways | `TestCalls/completed_remote_bye_tcp_with_media`, `test/e2e/inbound_test.go:TestInbound/streamed_media_both_ways_caller_bye`, `test/e2e/wire_test.go:TestPCMUTrunk` | e2e |
| Drop oldest when the socket backs up; count drops | `test/e2e/calls_test.go:TestCalls/ws_back_pressure_drops_counted`, `internal/ws/conn_test.go:TestBackPressureDropsOldestMediaAndKeepsControl` | e2e, unit |
| `mark` echoed after play-out (`cleared: false`), or at once when `clear` drops its audio (`cleared: true`) | `test/e2e/calls_test.go:TestCalls/marks_and_clear`, `internal/media/playout_test.go` | e2e, unit |
| Upgrade signed; refused upgrade → `stream_unavailable` | `test/e2e/guards_test.go:TestSignatureMismatch` (wrong secret → 401 → `stream_unavailable`), `test/e2e/calls_test.go:TestCalls/stream_unavailable` (503), `internal/ws/conn_test.go:TestDialSignedUpgrade` | e2e, unit |
| Socket lost mid-call → reconnect, resumed `start`, pending marks echoed with `cleared: true`, media flows again (ADR 0027) | `TestCalls/stream_reconnect`, `internal/session/reconnect_test.go`, `internal/media/reconnect_test.go`, `internal/ws/conn_test.go:TestResumedStartContinuesMediaTime` | e2e, unit |
| Reconnect to a consumer that accepts the upgrade but never reads (stalled reader) → `stream_lost` when the window passes, not one ping timeout per reconnect; a reconnect completes only on a pong or frame | `test/e2e/reconnect_stalled_test.go:TestReconnectToStalledConsumerBoundedByWindow`, `internal/session/reconnect_stalled_test.go:TestReconnectStalledConsumerBoundedByWindow`, `TestReconnectCompletesWhenSocketAnswers`, `internal/ws/alive_test.go` (first ping at open, `Alive` on pong or frame, never without) | e2e, unit |
| Socket lost and reconnects refused → `stream_lost` after the window; reconnect cap; hang-up during reconnect | `TestCalls/stream_lost`, `TestInboundOutcomes/in_stream_lost`, `internal/session/reconnect_test.go:TestReconnectWindowExpires`, `TestReconnectLimit`, `TestHangupDuringReconnect` | e2e, unit |

### Callbacks

| Requirement | Tests | Level |
|---|---|---|
| `ringing`, `answer`, `hangup` with `sip_status`, `q850`, `ended_by`, `answered`, duration | every e2e call (schemas checked); `test/e2e/outcomes_test.go:TestFailureMapping` checks each field per row | e2e |
| HMAC-SHA256 over method, URL, timestamp, nonce, body | every e2e callback is verified; `test/e2e/guards_test.go:TestSignatureMismatch`; `internal/signing/vectors_test.go`, `FuzzVerify` | e2e, unit |
| Callback outbox (ADR 0028): save, delete when settled, replay after a restart with the same `event_id` and `sequence`, store errors non-fatal, Emit never waits | `internal/callbacks/store_test.go:TestStoreReplayAfterRestart`, `TestStoreSettledAndNotifyEvents`, `TestStoreErrorsAreNotFatal`, `TestSlowStoreNeverBlocksEmit`, `TestRestoreOrderAndCleanup`; `internal/app/outbox_test.go:TestCallbackStoreRestoredAtStart` | unit, int |
| `edge-started` (ADR 0044): one per consumer and start with that process's boot id, sent when the control API serves and never by a failed start; retried with the same event id; a 4xx drops it; not held back by a full queue or another consumer; never in the outbox; given up at once at shutdown | `internal/callbacks/announce_test.go`; `internal/app/edgestarted_it_test.go`; with recovered calls `internal/app/journal_it_test.go:TestDialogJournalRecovery`; planned restart `test/e2e/scenario_restart_test.go:TestScenarioEdgeRestart` | e2e, int, unit |
| Retry with backoff on 5xx/timeouts, order kept per call | `test/e2e/calls_test.go:TestCalls/callback_retries_after_503_keep_order`, `internal/callbacks/dispatcher_test.go:TestDispatcherOrderingUnderRetries`, `TestDispatcherRetriesTimeoutsAndConnectErrors` | e2e, unit |

### Limits and trunk health

| Requirement | Tests | Level |
|---|---|---|
| CPS per trunk (token bucket) | `test/e2e/limits_test.go:TestTrunkCPS` (INVITEs ≥ 0.8 s apart at cps 1; refused `trunk_cps` unsent at cps 0.2), `internal/limits/limits_test.go:TestTrunkCPS` | e2e, unit |
| CPS per consumer | `internal/limits/limits_test.go:TestConsumerCPS` | unit |
| Channel ceiling per trunk | `test/e2e/limits_test.go:TestChannelCeilings` (`trunk_channels`, unsent, health `active_channels`) | e2e |
| Channel ceiling per consumer | `test/e2e/ops_test.go:TestQuotaIsolation` (`consumer_channels`) | e2e |
| Global ceiling, reservations kept | `test/e2e/limits_test.go:TestChannelCeilings` (`global_channels`; the other consumer's reserved channel still works) | e2e |
| Out of RTP ports or file descriptors → retryable 503, not 500 | `test/e2e/exhaustion_test.go:TestRTPPortExhaustion` (one-pair range: dial `503 capacity_exceeded` `rtp_ports` with Retry-After 1, inbound SIP 503 Retry-After 1, metrics, calls work again when the pair frees), `internal/session/exhaustion_test.go` (EMFILE/ENFILE/ENOBUFS → `system_resources`, other bind errors stay 500) | e2e, unit |
| OPTIONS every 30 s; three failures → down, dials refused unsent | `test/e2e/ops_test.go:TestTrunkDown`, `test/e2e/api_test.go:TestTrunkCheck/options_timeout_three_times_is_down`, `internal/trunks/prober_test.go:TestProbeLoopStateMachine` | e2e, unit |

## Phase 2 — recording and operations

| Requirement | Tests | Level |
|---|---|---|
| Recorder, stereo, one channel per side | `test/e2e/api_test.go:TestRecordingOnDemand` (channel 0 trunk, channel 1 consumer, aligned, no leakage), `internal/recording/recorder_test.go:TestRecorderAlignment` | e2e, unit |
| Record at dial time | `test/e2e/ops_test.go:TestRecording` | e2e |
| Record on demand mid-call (`POST /v1/calls/{id}/recording`) | `test/e2e/api_test.go:TestRecordingOnDemand` (202, then 200, 404 for another consumer, 409 after end, file starts at the request), `internal/session/recording_test.go:TestStartRecordingMidCall` | e2e, int |
| Upload to the consumer's bucket/prefix, then recording callback | `test/e2e/ops_test.go:TestRecording` (in-memory store; S3 client in `internal/recording/s3store_test.go`) | e2e, unit |
| Crash-recovery journal (ADR 0030): atomic 0600 writes off the actor, corrupt entries skipped, concurrent calls, Delete cancels a queued Save, Delete returns only once the removal is on disk (crash right after it) and is bounded; entry saved after the answer callback (inbound: at our 200, before the ACK; dropped when the ACK never comes) and durably deleted before the hangup; BYE from a journal record (UDP/TCP, inbound/outbound, before the inbound ACK, 481, silence); a 401/407 to the recovery BYE reported as `bye_challenged`; recovery (attempts, parallel cap, sequences, recording moved after the hangup, GET); through two real edges with the source filter allowance | `internal/journal/journal_test.go`, `internal/sip/dialog/record_test.go:TestByeFromRecord*`, `internal/session/recover_test.go:TestJournal*`, `TestRecover*`, `internal/recording/sequence_test.go:TestRaiseNextSequence`, `internal/app/journal_it_test.go:TestDialogJournalRecovery`, `test/smoke/crash_test.go:TestSIGKILLAndRestart` | unit, int, smoke |
| Upload failure, spool retry, start-up scan after a crash | `test/e2e/ops_test.go:TestSpoolRecoveryAfterRestart`, `internal/recording/spool_test.go:TestScanRepairsUnclosedRecording`, `internal/recording/callback_durability_test.go:TestUploaderCallbackSurvivesCrash` | e2e, unit |
| Spool write error mid-call → recording uploaded with `truncated: true` (flag persisted across a restart, metric) | `internal/recording/truncated_test.go:TestTruncatedRecordingFlagged`, `TestTruncatedSurvivesRestart`, `TestTruncatedSurvivesCrashBeforeSave` (killed between the write error and the metadata save), `TestCompleteRecordingNotTruncated`; `internal/recording/diskfail_test.go:TestRecordingDiskFullMidCall` (real EFBIG); schema in `internal/callbacks/codec_test.go:TestRecordingSchemaStatusFields`; metric in `internal/app/metrics_it_test.go:TestMetricsEveryFamilyExposed` | unit, int |
| Recording URL endpoint (302 to presigned URL) | `test/e2e/ops_test.go:TestRecording` | e2e |
| Metrics with a `consumer` label, Prometheus scrape | `test/e2e/calls_test.go:TestCalls/metrics`, metrics checked in `TestTrunkDown`, `TestDrain`, `TestSourceFlood`, `TestInboundTCP`; `internal/telemetry/metrics_test.go:TestScrapeMatchesTable` | e2e, unit |
| Metric manifest lists every name and label | `internal/telemetry/manifest_test.go:TestManifest` | unit |
| JSON logs with `log/slog`, secrets redacted | `internal/telemetry/logger_test.go:TestNewLoggerJSONAndLevel`, `TestNewLoggerRedactsSecrets`, `internal/core/secret_test.go:TestSecretNeverLogged` | unit |
| Drain mode | `test/e2e/ops_test.go:TestDrain` | e2e |
| Graceful shutdown | `test/e2e/ops_test.go:TestStopEndsLiveCalls`, `cmd/gossip/main_test.go:TestBinarySIGTERM` | e2e |

## Phase 3 — inbound and registration

| Requirement | Tests | Level |
|---|---|---|
| Match source IP to trunk and To to DID | `test/e2e/inbound_test.go:TestInbound/streamed_media_both_ways_caller_bye`, `test/e2e/guards_test.go:TestInboundTCP/routed` | e2e |
| Match by registration | `test/e2e/inbound_test.go:TestRegisterMode`, `internal/register/sip_test.go:TestRegisteredTrunkMatchesInbound` | e2e, int |
| No match → 403/404, counted, no callback | `test/e2e/inbound_refusals_test.go:TestInboundRefusals` (404 `unknown_number`, 403 `wrong_trunk`, 403 `no_trunk`: `sip_invites_total{direction="inbound",result}` increments and neither consumer gets an offer or a callback), `TestInbound/unknown_number_404`, `TestInbound/unknown_source_gets_nothing`, `TestInboundTCP/unknown_source`; 403 `ambiguous_number` when a shared source's number matches DIDs of two consumers: `internal/inbound/router_test.go:TestSharedSourceAmbiguousNumber` | e2e, unit |
| 100, then offer within 4 s; `stream` → 180, 200, ACK, WS | `TestInbound/streamed_media_both_ways_caller_bye` | e2e |
| `reject` with `sip_status` | `TestInbound/consumer_reject` (486), `TestInboundOutcomes/in_reject_603` | e2e |
| No answer in time → 480, or fallback clip | `TestInbound/offer_timeout_480`, `TestInbound/offer_timeout_fallback_clip`, `TestInboundOutcomes/in_offer_invalid`, `TestInboundOutcomes/in_fallback_caller_bye` | e2e |
| DID API with single ownership | `TestInbound/did_ownership`, `internal/dids/table_test.go` | e2e, unit |
| REGISTER mode: refresh before expiry, backoff, metrics | `test/e2e/inbound_test.go:TestRegisterMode` (refresh), `internal/register/sip_test.go:TestSIPAuthFailureBacksOffSlowly`, `TestSIPServiceUnavailableRetryAfter`, `internal/register/manager_test.go:TestBackoffAndRetryAfter` | e2e, int |
| CANCEL before the INVITE is routed: 487, no call, no offer, no callback, one log line | `internal/sip/dialog:TestInboundCancelledBeforeRouting` | unit |
| `inbound-status` callback at the end | every `TestInbound*` subtest | e2e |

## §4 failure mapping

All outbound `call_outcomes` rows with a trunk final response or BYE in
`api/fixtures/failure-mapping.json` run through `test/e2e/outcomes_test.go:TestFailureMapping`
over UDP (and 4 of them over TCP). The table below names the brief's rows.

### Call outcomes

| Brief row | Tests | Level |
|---|---|---|
| 200 then BYE / 16 → `completed` | `TestFailureMapping/remote_bye*` (udp, tcp), `TestCalls/delete_after_answer` | e2e |
| 486, 600 / 17 → `busy` | `TestFailureMapping/final_486*`, `final_600`, `final_*_q17` | e2e |
| 480, 408 / 18, 19, or ring timeout → `no_answer` | `TestFailureMapping/final_480*`, `final_408`, `TestCalls/ring_timeout*` | e2e |
| 487 after our CANCEL; 603 / 21 → `canceled` | `TestCalls/delete_before_answer`, `TestFailureMapping/final_487*`, `final_603`, `final_*_q21` | e2e |
| 404, 484, 604 / 1, 28 → `failed`, `invalid_number` | `TestFailureMapping/final_404*`, `final_484`, `final_604`, `final_*_q1`, `final_*_q28` | e2e |
| 5xx / 34, 38, 41, 42 → `failed`, `carrier_congestion` | `TestFailureMapping/final_50*`, `final_580`, `final_*_q34/q38/q41/q42` | e2e |
| 488, 415 → `failed`, `media_not_acceptable` | `TestFailureMapping/final_488`, `final_415` | e2e |
| A 2xx (or inbound ACK) without a usable G.711 answer → `failed`, `media_not_acceptable`, `ended_by: system`, `sip_status`/`q850` null (`answer_unusable`, `in_answer_unusable`) | `TestCalls/trunk_offers_no_g711`; `internal/session/dial_test.go` (unusable 2xx before any 1xx), `internal/session/inbound_test.go` (`EndAnswerUnusable`) | e2e, unit |
| no RTP 30 s → `completed`, `media_timeout` | `TestCalls/media_timeout_silent_trunk`, `TestInboundOutcomes/in_media_timeout` | e2e |

Edge-made endings in the fixture are covered too: `TestCalls/max_duration`,
`TestCalls/session_expired`, `TestCalls/stream_lost`, `TestCalls/stream_unavailable`,
`TestDrain`, `TestStopEndsLiveCalls`, and the inbound rows in `TestInbound` and
`TestInboundOutcomes`. `transport_error_*` and `internal_error_*` are unit-level only
(`internal/session/outcomes_test.go:TestCallOutcomes`).
The `stop` frame carries the ending's own reason (`system_shutdown` only for a drain):
`TestCallOutcomes`, `TestInboundOutcomes` (`wantStop`), `TestStopReasonPerEnding`, and
`internal/ws/frames_test.go:TestStopReasonsMatchSchema` (the edge's reasons are exactly the
`ws-stop.json` enum).

### Errors before any 1xx

| Brief row | Tests | Level |
|---|---|---|
| 401/407 after digest → `auth_rejected` | `TestFailureMapping/pre_401`, `pre_407/udp`, `pre_407/tcp`, `TestCalls/digest_wrong_password_*` | e2e |
| 403 or other 4xx → `refused` | `TestFailureMapping/pre_403`, `pre_404*`, `pre_486`, `pre_480_q17`, `pre_488`, `pre_302`, `pre_603`, `pre_604` | e2e |
| 429, or 503 with Retry-After → `rate_limited` | `TestFailureMapping/pre_429`, `pre_429_ra`, `pre_503_ra/udp`, `pre_503_ra/tcp` (Retry-After header and `retry_after_s`) | e2e |
| 5xx → `refused` with status | `TestFailureMapping/pre_500`, `pre_503`, `pre_503_q34` | e2e |
| No response, DNS or connect failure → `not_sent` | `TestFailureMapping/pre_no_response`, `pre_connect_failure` (closed TCP port); DNS at PUT: `internal/netguard/resolve_test.go:TestResolvePublicResolverError`; TCP reset: `internal/session/classify_test.go:TestPre1xxErrors` (fixture rows) | e2e, unit |

## §6 explicit e2e list

| Item | Tests |
|---|---|
| Every row of §4 | see above |
| Inbound routed | `TestInbound/streamed_media_both_ways_caller_bye`, `TestInboundTCP/routed` |
| Inbound rejected | `TestInbound/consumer_reject`, `TestInboundOutcomes/in_reject_603` |
| Unknown IP | `TestInbound/unknown_source_gets_nothing` (UDP), `TestInboundTCP/unknown_source` |
| Offer timeout with fallback | `TestInbound/offer_timeout_fallback_clip`, `TestInboundOutcomes/in_fallback_caller_bye` |
| Recording upload | `TestRecording`, `TestRecordingOnDemand` |
| Upload failure with spool recovery | `TestSpoolRecoveryAfterRestart` |
| Drain | `TestDrain`, `TestStopEndsLiveCalls` |
| Quota isolation between two consumers | `TestQuotaIsolation`, `TestChannelCeilings` |
| DID ownership conflict | `TestInbound/did_ownership` |
| Trunk down after failed OPTIONS | `TestTrunkDown`, `TestTrunkCheck/options_timeout_three_times_is_down` |

## Scenario stories (`make scenario`, build tag `scenario`)

Multi-call, multi-minute (compressed timers) stories of how the two consumers use the edge.
Each one ends by checking the whole contract: callbacks signed and in order (fakeconsumer),
exactly one hangup / inbound-status per call with the right status and reason, metrics that
add up to the calls made, and no leak: no live call, `sip_calls_active` 0, a full RTP port
pool and no goroutine left once the edge, trunks and consumers are closed.

| Story | Test (`test/e2e/scenario_*_test.go`) |
|---|---|
| Agency predictive campaign: 200 dials in bursts over two 10 CPS trunks, realistic outcome mix, agents' audio both ways and DTMF, random DELETEs, abandons, max_duration; INVITE arrival times respect each token bucket | `TestScenarioAgencyPredictiveCampaign` |
| voice-core AI calls: inbound streams, TTS in irregular chunks, marks, barge-in by DTMF or speech then clear (exact echo order and cleared flags), recording on demand, caller BYE | `TestScenarioVoiceCoreAI` |
| Announcements: whole prompt heard byte for byte at the trunk over its length, hang up on mark echo; a 4 s burst keeps the newest 2 s and counts drops | `TestScenarioAnnouncements` |
| Mixed tenants at their quotas on one trunk IP, 30 s callback outage of one consumer | `TestScenarioMixedTenants` |
| Trunk OPTIONS flap during a campaign (failover, no INVITE while down); registrar refusal and recovery; trunk re-PUT with a new address under live calls | `TestScenarioTrunkFlap`, `TestScenarioRegisterRecovery`, `TestScenarioTrunkReaddress` |
| Edge restart: consumers told by `edge-started`, boot id confirmed through health and tables re-pushed without polling, recording spool and callback outbox (MemoryStore) delivered after the restart | `TestScenarioEdgeRestart` |
| Campaign through a digest aggregator over TCP: one challenge per call, CPS on first INVITEs, one TCP connection | `TestScenarioAggregatorCampaignTCP` |
| Admin drain during a campaign with inbound calls up | `TestScenarioDrainDuringCampaign` |
| Long calls: 30+ session refreshes, hold/unhold, one media socket reconnect | `TestScenarioLongCalls` |

## Security guards

The guards carry `guard:Mn` comments in the code. `scripts/mutation-guards.sh` (`make
mutation`, CI job `mutation`) disables each one in a temporary copy of the tree and requires
the tests below to fail; the mutants and their test commands are in
`scripts/mutation-guards.txt`, and a marker without a mutant fails the script.

| Guard | Tests that fail when it is removed | Level |
|---|---|---|
| Signature check (M1, `internal/signing/verify.go`) | `internal/signing:TestVectorsVerify`, `TestVerifyTable`, `TestVerifyTamper`, `TestVerifyReplay`; `test/e2e/guards_test.go:TestSignatureMismatch` | e2e, unit |
| Source-IP drop (M2, `internal/netguard/filter.go`, `internal/sip/filter.go`) | `internal/netguard:TestSourceFilterMembership`; `internal/sip:TestUnknownSourceGetsNothingUDP`, `TestUnknownSourceGetsNothingTCP`; `test/e2e:TestInbound/unknown_source_gets_nothing`, `TestInboundTCP/unknown_source` | e2e, int |
| Per-IP rate limit (M2, `internal/sip/filter.go`) | `internal/sip:TestRateLimitNewRequestsButNeverResponses`; `test/e2e/guards_test.go:TestSourceFlood` (flood mostly dropped and counted, never banned) | e2e, int |
| Quota isolation (M3, `internal/limits`) | `internal/limits:TestChannelModel`, `TestConsumerAtMaxNeverBlocksReservation`, `TestConsumerCPS`; `test/e2e:TestQuotaIsolation`, `TestChannelCeilings` | e2e, unit |
| Consumer bound to the API request (M3-api, `internal/control/auth.go`) | `internal/control:TestIsolation`, `TestAuth`; `test/e2e:TestQuotaIsolation` | e2e, unit |
| Idempotency keys evicted per consumer (M3-idem, `internal/control/idempotency.go`) | `internal/control:TestIdemStoreBoundIsPerConsumer` | unit |
| `409 conflict` details match `error.json` (recording POST `state` / `reason`, GET `recording_status`; no undocumented keys) | `internal/session/recording_test.go:TestRecordingConflictsMatchErrorSchema`, `test/conformance/app_test.go:TestRequestFixturesThroughTheApp/recording-conflict` | unit, conformance |
| Idempotency body comparison by JSON value: number spelling (`1`, `1.0`, `1e0`) does not matter, exact values (beyond 2^53, huge exponents) stay distinct | `internal/control:TestBodyHashCanonicalNumbers` | unit |
| No second dial after a restart: `X-Gossip-Expected-Boot-Id` (M68, `internal/control/handlers_calls.go`, ADR 0046) | `internal/control:TestExpectedBootID` (key unused, before the look-up, draining, malformed); `test/smoke/crash_test.go:TestRepeatedDialAfterRestart` (SIGKILL, no second INVITE) | smoke, unit |
| No second dial after a 500: an outcome after which an INVITE cannot be ruled out keeps the key (M69, `internal/control/handlers_calls.go`; M70, `internal/session/panics.go`, ADR 0046) | `internal/control:TestIdempotencyPanicInDialKeepsKey`, `TestDialAnswerThatCannotBeRendered`, `TestIdempotencyStoresOnlyPostSendOutcomes`, `TestIdempotencyPanicBeforeDialReleasesKey`, `TestInviteReason` (what the client is told: sent, not sent, unknown); `internal/session:TestDialFailureAfterInviteEndsTheCall`, `TestInvitePanicIsNotNotSent`, `TestDialAlwaysAnswers` | unit |
| A panic while the INVITE is sent is not reported as not sent, and the leg is cancelled (M71, `internal/sip/dialog/layer.go`, ADR 0046) | `internal/sip/dialog:TestInvitePanicReturnsTheDialog` | unit |
| One final callback for a call whose end panicked: not lost, a repeat has the same `event_id`, none for a call the consumer was not told of (M72, `internal/session/call_end.go`, ADR 0046) | `internal/session:TestFinalCallbackAfterPanic`, `TestPanicBeforeInvite` | unit |
| An inbound INVITE gets a final response even if rejecting it panics (M73, `internal/session/panics.go`) | `internal/session:TestInboundPanicTwiceStillAnswers` | unit |
| One panic anywhere in a call's actor: Dial answers, the call ends, no channel, port or journal entry is left, one final callback | `internal/session:TestOnePanicAnywhereOutbound`, `TestOnePanicAnywhereInbound` | unit |
| A journal whose Delete panics every time costs neither the final callback nor the call's channel | `internal/session:TestJournalDeleteAlwaysPanics` | unit |
| A panic before the call's actor owns them releases the channel and ports (M55, `internal/session/manager.go`, ADR 0042) | `internal/session:TestInboundPanicBeforeOwnershipReleasesLeaseAndPorts`, `TestPanicBeforeTheActorReleasesTheChannel` | unit |
| DID ownership (M4, `internal/dids/table.go`) | `internal/dids:TestSingleOwnership`, `TestConcurrentOwnership`; `test/e2e:TestInbound/did_ownership` | e2e, unit |
| SSRF refusal (M5, `internal/netguard/resolve.go`) | `internal/netguard:TestResolvePublic`; `internal/trunks:TestPutRefusesNonPublicHosts`; `test/e2e/ops_test.go:TestSSRFRefusal` | e2e, unit |
| RTP latching | `test/e2e/wire_test.go:TestRTPHijackIgnored`; `internal/rtp/latch_hijack_test.go`, `internal/rtp/stream_security_test.go` | e2e, unit |
| Consumer URL allowlist | `test/e2e/api_test.go:TestControlAPIMisc/url_allowlist` (stream, callback and offer URLs; the query is never echoed); `internal/control/urlallow_test.go`, `internal/urlpolicy/urlpolicy_test.go`, `FuzzURLAllowed` | e2e, unit |
| Destination prefix allowlist per trunk | `test/e2e/calls_test.go:TestCalls/destination_prefix_refused` | e2e |
| Consumer isolation of calls, trunks, DIDs, idempotency keys | `TestQuotaIsolation`, `TestInbound/did_ownership`, `TestControlAPIMisc/idempotency_key_per_consumer`, `TestRecordingOnDemand` (other consumer 404) | e2e |
| OTLP export switch (M30, `internal/telemetry/otel.go`) | `internal/telemetry:TestNewOTelDisabledBuildsNothing`; `internal/app:TestOTelSwitchOffBuildsNothing`; `test/e2e:TestOTelDisabledSendsNothing` | e2e, int, unit |
| No secret in OTLP logs (M31, `internal/telemetry/loghandler.go`) | `internal/telemetry:TestSecretNeverInOTLP` | unit |
| No phone number in span attributes (M32, `internal/telemetry/mask.go`) | `internal/telemetry:TestMaskE164`; `internal/session:TestNoPhoneNumberInSpans`; `test/e2e:TestOTelEndToEnd` | e2e, unit |
| Bounded metric label set (M33, `internal/telemetry/metrics.go`) | `internal/telemetry:TestForbiddenLabelRefused` | unit |
| OTLP enqueue never blocks (M34, `internal/telemetry/otel_batch.go`) | `internal/telemetry:TestBatcherNeverBlocks` | unit |
| Plain-HTTP OTLP endpoint only to loopback (M35, `internal/config/otel.go`) | `internal/config:TestOTelEndpoint` | unit |

## Contracts (`api/`)

| Contract | Tests | Level |
|---|---|---|
| OpenAPI document valid; handlers match it | `test/conformance/openapi_test.go:TestOpenAPIDocument`, every e2e control call (validating client) | e2e |
| Fixtures validate against the schemas | `test/conformance/fixtures_test.go:TestFixturesValidate` | unit |
| Request fixtures through the real app | `test/conformance/app_test.go:TestRequestFixturesThroughTheApp` | int |
| AsyncAPI document: 3.0.x, every payload `$ref` resolves to `api/schemas`, the frame set and directions match the edge, examples validate | `test/conformance/asyncapi_test.go:TestAsyncAPIDocument` | unit |
| Callback and frame schemas | `internal/callbacks/codec_test.go`, `internal/ws/frames_test.go`, and every e2e callback and frame | e2e, unit |
| Signing spec test vectors | `internal/signing/vectors_test.go` | unit |
| Failure mapping fixture | `internal/session/classify_test.go:TestMapsMatchFixture`, `test/e2e/outcomes_test.go:TestFailureMapping` | e2e, unit |

## Process and deployment (smoke)

| Requirement | Proof | Level |
|---|---|---|
| Start-up logs are JSON lines with time, level, msg; development switches warn; no secret value in any output | `test/smoke/startup_test.go:TestStartupOpsAndAuth`, `checkNoSecrets` in every smoke test | smoke |
| Bad configuration: exit 2, one line per problem naming the variable, nothing bound, no secret echoed (20 classes) | `test/smoke/startup_test.go:TestBadConfiguration/*`, `internal/config/config_test.go` | smoke, unit |
| Inbound limits documented as "0 disables" start with 0 and refuse nothing | `test/smoke/inbound_test.go:TestInboundLimitsOff`, `internal/config/config_test.go` (`inbound admission zero disables`), `internal/limits:TestInboundConfirm` | smoke, unit |
| Development address overrides refused unless `GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP`; production guards by default | `internal/config/config_test.go:TestDevelopmentAddressOverrides`, `internal/trunks/guard_test.go:TestDevelopmentGuard`, `test/smoke/startup_test.go:TestProductionGuardsByDefault`, `TestBadConfiguration/private_trunk_hosts_on_a_production_edge` | smoke, unit |
| `/healthz` and `/metrics` on the ops address only; health views and `X-Gossip-Boot-Id`; control API refuses missing, wrong and misplaced tokens | `test/smoke/startup_test.go:TestStartupOpsAndAuth` | smoke |
| Outbound call through the binary (answer, WS start, media both ways, DELETE, hangup) with the recording in the spool; inbound call to a DID with media both ways | `test/smoke/calls_test.go:TestCallsThroughBinary/*` | smoke |
| SIGTERM: drain, `503 draining`, `system_shutdown` at the deadline or exit as soon as calls end, exit 0 within the bound; a second SIGTERM does not cut the drain | `test/smoke/calls_test.go:TestSIGTERMDrain/*` | smoke |
| SIGKILL with two answered calls (one recorded, one with session timers) then restart on the same spool: BYE `Q.850;cause=41;text="edge_restart"` to both trunk legs within 5 s, one `hangup` completed/`edge_restart` per call with the next sequence, the recording callback after it, GET answers the outcome, journal emptied; recording repaired and queued, new boot id, empty trunk table (ADR 0030); one `edge-started` per consumer and process | `test/smoke/crash_test.go:TestSIGKILLAndRestart` | smoke |
| Crash loop: killed twice right after starting while one consumer is down; that consumer then gets the living process's `edge-started` only, the other one per process | `test/smoke/crash_test.go:TestCrashLoopEdgeStarted` | smoke |
| Address in use (control, ops, SIP): exit 1 with an error naming it | `test/smoke/startup_test.go:TestPortInUse/*` | smoke |
| Post-deploy checker `cmd/gossip-smoke`: every check, JSON and text output, exit code per failure class, optional test call | `test/smoke/smokecheck_test.go:TestSmokeCheckAgainstBinary/*`, `cmd/gossip-smoke/smoke_test.go` | smoke, unit |
| Go-live settings: `GOSSIP_SESSION_EXPIRES` bounds and use on the INVITE; edge-wide destination allowlist (403, effective list, no INVITE); trunk `allowed_caller_ids` (400 `caller_id_not_allowed`, no INVITE); identical trunk PUT is a no-op | `internal/config/golive_test.go`, `internal/app/golive_it_test.go:TestSessionExpiresFromConfig`, `TestDialAllowlists`, `internal/trunks/golive_test.go` | unit, integration |
| Secrets from `<VAR>_FILE` (trimmed; both set, unreadable or empty refused without echoing values); `GOSSIP_ALLOW_INSECURE_URLS` refused on a production configuration; the env example holds no secret and draws no warning | `internal/config/golive_test.go:TestSecretFiles`, `TestInsecureURLsNeedPrivateExternalIP`, `readme_test.go:TestEnvExampleLoads`, `test/smoke/startup_test.go:TestBadConfiguration/token_and_token_file_both_set`, `/insecure_urls_on_a_production_edge` | unit, smoke |
| Consumer TLS: `GOSSIP_CONSUMER_CA_FILE` trusted by the egress client (and refused without it); `SSL_CERT_FILE` honoured | `internal/app/golive_it_test.go:TestEgressConsumerCAFile`, `TestEgressSSLCertFile` | integration |
| `/readyz`: SIP served, spool writable, not draining, `?min_trunks=N`; `/healthz` stays liveness; `gossip-smoke` checks it, `-wait-trunks-up`, `-version` | `internal/app/golive_it_test.go:TestReadyz`, `cmd/gossip-smoke/smoke_test.go:TestReadyzFailsOps`, `TestWaitTrunksUp`, `TestVersionFlag`, `test/smoke/smokecheck_test.go:TestSmokeCheckAgainstBinary/version_and_wait_trunks_up` | integration, unit, smoke |
| Start-up warnings: no destination allowlist, a consumer that can take every channel; one `stopped` line; quotas and RTP range on `starting` | `internal/config/golive_test.go:TestWarnings`, `internal/app/golive_it_test.go:TestStartupWarnings`, `cmd/gossip/main_test.go:TestRunStopsOnCancel` | unit, integration |

## Chaos, fault injection and soak (tags `chaos`, `soak`; nightly)

Run with `make chaos` and `make soak` (`.github/workflows/nightly.yml`). Impairment comes from
`test/netem` (seeded; `GOSSIP_CHAOS_SEED` replays a run).

| Fault | Test (`test/e2e/`) | What must hold |
|---|---|---|
| SIP over UDP with 20 % loss, duplicates, reordering, jitter (both directions); CANCEL and CANCEL/200 races; inbound BYE and CANCEL | `chaos_sip_test.go:TestChaosSIPLossy` | calls set up by retransmission or fail cleanly (504 `not_sent`, 502 `refused`); one ending per call; no trunk leg left up; no leak |
| SIP through a standalone UDP proxy (netem.Proxy) with loss and delay | `chaos_sip_test.go:TestChaosSIPViaProxy` | full calls with local and remote BYE; in-dialog requests cross the proxy |
| RTP loss 5–20 %, bursts, jitter to 80 ms, reordering, duplicates; SSRC change; 10 s blackhole; permanent blackhole with the production 30 s no-RTP timeout | `chaos_rtp_test.go:TestChaosRTP` | 50 media frames/s to the consumer throughout; a 10 s gap does not end the call; the timer fires at 30 s, not before |
| Corrupted, truncated and absurd SIP and RTP from an allowed source at about 4000 packets/s | `chaos_malformed_test.go:TestChaosMalformedFlood` | no panic; the attacked call keeps 50 frames/s; other calls set up and end normally; drops counted |
| Callback endpoint answering 500, dropping the connection, timing out or slow for `GOSSIP_CHAOS_OUTAGE` | `chaos_consumer_test.go:TestChaosCallbackOutage` | calls end on time; afterwards every callback arrives in order, none dropped |
| Media socket dropped repeatedly, reconnect refused, upgrade refused, never-reading consumer, garbage frames | `chaos_consumer_test.go:TestChaosMediaSocket` | reconnects up to 5 then `stream_lost`; `stream_unavailable`; garbage counted, socket kept; one ending per call |
| Offer endpoint flapping (500, invalid JSON, time-out, reject, out-of-prefix URL, stream) | `chaos_consumer_test.go:TestChaosOfferFlapping` | only valid stream answers stream; one inbound-status each |
| Object store failing then recovering; spool unusable mid-call; spool full (tmpfs, root only) | `chaos_storage_test.go:TestChaosStorage` | call outcomes unchanged; one recording callback per pending recording; spool drains |
| SIGKILL of the edge process mid-call; restart on the same SIP port and spool with `cmd/gossip`'s defaults (dialog journal on, `NopStore`) | `chaos_crash_test.go:TestChaosCrashRestart` | both orphaned trunk legs get BYE with Q.850 41 `edge_restart` before serving; one `hangup` completed/`edge_restart`/system per call (sequence after the answer, `recording_pending`); recordings recovered and announced after it; journal empty (ADR 0030) |
| The same with an injected durable outbox | `chaos_crash_test.go:TestChaosCrashRestartOutbox` | outbox re-sends pending answer callbacks with their ids and sequences; the journal's `edge_restart` hangup follows (ADR 0028) |
| RTP pool exactly at the channel ceiling under churn, with a squatted port; channel ceilings under bursts (outbound and inbound) | `chaos_resource_test.go:TestChaosPortPoolAtCeiling`, `TestChaosChannelLimitsBurst` | refusals are 503 `capacity_exceeded` / 429 `quota_exceeded` / SIP 503; never over the ceiling |
| Edge process with GOMAXPROCS=1 and 20 calls; with RLIMIT_NOFILE=96 | `chaos_resource_test.go:TestChaosChildGOMAXPROCS1`, `TestChaosChildFDPressure` | pacing kept, no lost frames; under fd pressure the edge refuses or ends calls cleanly and recovers |
| Wall-clock steps | `internal/rtp/stream_test.go:TestStreamLastRTPKeepsMonotonicClock`, `internal/netguard/filter_test.go:TestSourceFilterSurvivesClockStepBack` | timers use the monotonic clock |
| Soak: 10 CPS mixed traffic (outbound, inbound, recordings, consumer hang-ups), echo media | `soak_test.go:TestSoak` | zero violations; no drift in goroutines, heap, fds, RTP pool; back to the idle baseline |

## OpenTelemetry (ADRs 0032–0036)

OTLP export of traces, metrics and logs; design and test plan in
[`telemetry-design.md`](telemetry-design.md) §8. The e2e tests export to the in-process OTLP
receiver `internal/telemetry/otlptest` (protobuf over real HTTP, gzip, 503 and black-hole
modes), so no collector binary is needed.

| Requirement | Proof | Level |
|---|---|---|
| One call's metrics, logs and full trace arrive, linked by trace id: control server span → `call` → `sip.invite`, `media_ws.connect`, `callback.deliver`, `recording.finalise`, `recording.upload` with the call's events; log records (with `call ended`) carry the trace id; a call histogram's exemplar points at the trace; resource `service.instance.id` = boot id | `test/e2e/otel_test.go:TestOTelEndToEnd/outbound` | e2e |
| The consumer's `traceparent` on `POST /v1/calls` is continued (same trace, parent = the consumer's span) and `X-Gossip-Trace-Id` returns it; callbacks and the media upgrade carry `traceparent` children of our spans | `test/e2e/otel_test.go:TestOTelEndToEnd/outbound`; `internal/control/tracing_test.go:TestTracingCreateCallContinuesTraceparent`, `TestTracingNewTraceAndErrorType`, `TestTracingNilPropagatorStartsNewTrace`; `internal/ws/tracing_test.go:TestDialSpanAndTraceparent`; `internal/callbacks/tracing_test.go:TestCallbackSpanPerAttempt`; `internal/telemetry/otel_test.go:TestTransportInjectsWithoutOverwriting` | e2e, unit |
| Inbound call is a trace of its own: `call` (SERVER root) → `sip.invite`, `inbound.offer` (offer carries `traceparent`), `media_ws.connect`, `callback.deliver` | `test/e2e/otel_test.go:TestOTelEndToEnd/inbound`; `internal/callbacks/tracing_test.go:TestOfferSpans`, `TestOfferSpansConnectionFailureAndTimeout` | e2e, unit |
| Collector refusing, answering 503 or black-holing: calls complete, `POST /v1/calls` stays prompt, drops and failures counted in `gossip_otel_dropped_total` / `gossip_otel_export_failures_total`, queues bounded, `Stop` within the HTTP shutdown budget | `test/e2e/otel_test.go:TestOTelCollectorDown`; `internal/app/otel_test.go:TestOTelBlackholeDoesNotDelayStop`; `internal/telemetry/otel_export_test.go:TestOTelShutdownWithinBudget`, `TestClassifyExportFailures`, `TestClassifyExportErrorTexts`, `TestClassifyConnectionRefused`, `TestExportWarnings`, `TestHandleError` | e2e, unit |
| Switch off ⇒ no exporter built, nothing sent, no trace header (M30) | `test/e2e/otel_test.go:TestOTelDisabledSendsNothing`; `internal/app/otel_test.go:TestOTelSwitchOffBuildsNothing`; `internal/telemetry/otel_test.go:TestNewOTelDisabledBuildsNothing`, `TestNilOTelIsSafeAndNoop`; `cmd/gossip/otel_test.go:TestRunOTelOffByDefault` | e2e, unit, int |
| Process wiring: `cmd/gossip` exports over OTLP and refuses bad `OTEL_*` values with exit 2; Stop flushes every signal under the process resource with the configured headers | `cmd/gossip/otel_test.go:TestRunExportsOverOTLP`, `TestRunOTelConfigError`; `internal/app/otel_test.go:TestOTelOptions`, `TestOTelExportsAndFlushesOnStop` | int |
| Configuration: defaults, every variable, refusals, endpoint rules (`http` only to loopback, M35), `_FILE` headers, values checked while off | `internal/config/otel_test.go:TestOTelDefaults`, `TestOTelVariables`, `TestOTelRefusals`, `TestOTelEndpoint`, `TestOTelHeadersFile`, `TestOTelValuesCheckedWhenDisabled`; `internal/config/boundaries_test.go:TestEveryDefaultEqualsUnset`, `TestDurationBoundaries`, `TestIntegerBoundaries`; `internal/config/readme_test.go:TestReadmeConfigTable`, `TestEnvExampleLoads` | unit |
| Exporters and resource: every signal to the endpoint, path joining, resource attributes and deployment, sampler choice, options win over `OTEL_*` environment, shutdown flushes within budget, header values scrubbed | `internal/telemetry/otel_export_test.go:TestOTelExportsEverySignal`, `TestSignalURL`, `TestBuildResource`, `TestHostArch`, `TestNewSampler`, `TestDefaultSamplerFollowsParent`, `TestOTelOptionsWinOverEnvironment`, `TestOTelShutdownFlushes`, `TestOTelTestExporters`, `TestNewOTelRefusesBadOptions`, `TestHeaderSecrets`; `internal/telemetry/otel_test.go:TestDeploymentFromServiceName` | unit |
| Batcher: enqueue never blocks (M34), batches and flushes, sends on interval, counts failures and shutdown drops, flushes within the deadline | `internal/telemetry/otel_batch_test.go:TestBatcherNeverBlocks`, `TestBatcherBatchesAndFlushes`, `TestBatcherSendsOnInterval`, `TestBatcherCountsExportFailures`, `TestBatcherShutdownFlushes`, `TestBatcherFlushWithinDeadline` | unit |
| Logs on stdout and OTLP: fan-out, shared level, severity, trace ids on both sinks, value conversion, stdout unchanged (golden), no stdout sink, never blocks on export, secrets never in OTLP (M31); lines bound to a span | `internal/telemetry/loghandler_test.go:TestLoggerFanout`, `TestLoggerDisabledOTelHasNoOTLPSink`, `TestLoggerLevelShared`, `TestLoggerTraceIDs`, `TestLoggerSeverity`, `TestLoggerOTLPValues`, `TestLoggerStdoutGolden`, `TestLoggerNoStdoutWritesNothing`, `TestSecretNeverInOTLP`, `TestLoggerNeverBlocksOnExport`, `BenchmarkLoggerFanout`; `internal/telemetry/spanlog_test.go:TestLoggerWithSpan*`; `internal/telemetry/logger_test.go`; `test/e2e/otel_test.go:TestOTelEndToEnd` (no secret in any payload) | e2e, unit |
| Call spans and events for every outcome (answered, busy, no answer, pre-1xx failure, cancel, ring timeout, stream lost and reconnect, inbound accept, reject, caller cancel, fallback), challenge event, child of the request, log lines carry the trace id, `call ended` measurements, first-frame hook | `internal/session/trace_test.go:TestCallSpansEveryOutcome`, `TestCallSpanEvents`, `TestCallSpanChildOfRequest`, `TestChallengeEvent`, `TestPre1xxTransportErrorSpan`, `TestCallLogsCarryTraceID`, `TestCallEndedLineMeasurements`, `TestFirstFrameHookConcurrent`; `internal/media/firstframe_test.go:TestBridgeFirstFrameOncePerDirection`, `TestBridgeNoFirstFrameWithoutAudio`; `internal/sip/dialog/uac_test.go:TestDigest` (challenge report); `internal/session/trace_bench_test.go:BenchmarkCallActorTracing` | unit |
| No phone number in any span attribute; masking table (M32) | `internal/session/trace_test.go:TestNoPhoneNumberInSpans`; `internal/telemetry/mask_test.go:TestMaskE164`; `internal/inbound/trace_test.go:TestRefusalSpans`; `test/e2e/otel_test.go:TestOTelEndToEnd` (no number in any span or metric received) | e2e, unit |
| Stored `traceparent` (callback outbox, recording spool, dialog journal) keeps restored work in the call's trace; `call.recover` in the crashed call's trace | `internal/callbacks/tracing_test.go:TestCallbackTraceSurvivesOutbox`, `TestRestoreIgnoresBadTraceParent`, `TestCallbackSpanExpired`, `TestCallbackNoTracerNoTraceparent`, `TestServerAddress`; `internal/recording/trace_test.go:TestUploadSpansContinueTheCallAfterRestart`, `TestUploadSpanRootWithoutTraceParent`; `internal/journal/traceparent_test.go:TestTraceParentRoundTrip`; `internal/session/trace_test.go:TestRecoverSpans`; `internal/telemetry/tracectx_test.go` | unit |
| Trunk check span and probe observer | `internal/trunks/probeobs_test.go:TestProbeObserver`, `TestCheckSpan` | unit |
| New metrics: call setup and media summary histograms, export health (observed counters), process gauges, exemplars from the call span, bounded label set (M33), OTLP (Mimir) names equal the Prometheus names, existing metrics unchanged | `internal/session/callmetrics_test.go:TestCallSetupAndMediaMetrics`, `TestUnansweredCallNoMediaSummary`, `TestInboundOfferMetric`; `internal/telemetry/observe_test.go:TestLabelAllowlist`, `TestForbiddenLabelRefused`, `TestExportHealth`, `TestProcessGauges`, `TestHistogramExemplarFromSpan`; `internal/telemetry/otlpnames_test.go:TestOTLPNamesEqualPrometheusNames`, `TestOTLPNameRules`, `TestOTLPSeries`; `internal/telemetry/metrics_test.go:TestCallMetrics`, `TestExistingMetricsUnchanged`, `TestTrunkProbeCounts`, `TestChannelLimits`; `internal/telemetry/manifest_test.go:TestTableInvariants`; `internal/telemetry/adapters/adapters_test.go`; `internal/app/metrics_it_test.go:TestMetricsEveryFamilyExposed`; `internal/app/late_test.go`; `internal/telemetry/otel_export_test.go:TestPrometheusPageUnchangedByOTLP` | unit, int |
| Grafana rules and dashboard on the OTLP names, in step with the Prometheus rules file and Terraform | `grafana/grafana_test.go:TestRulesUseOTLPNames`, `TestCheckerCatchesDrift`, `TestRulesInStepWithPrometheusFile`, `TestRulesShape`, `TestTerraformReadsRules`, `TestDeploymentTemplatePinned`, `TestDashboard`, `TestRenderPromtool`; `internal/telemetry/alerts_test.go:TestAlertRulesUseOTLPNames` | unit |
| Test portal sends `traceparent` and shows the trace id | `internal/testportal/edge/trace_test.go:TestControlRequestsCarryTraceparent`, `TestTraceIDOnTransportError`, `TestNewTraceParent`; `internal/testportal/hooks/trace_test.go:TestOfferKeepsTraceID`; `internal/testportal/model/trace_test.go:TestTraceIDFromTraceParent`; `internal/testportal/web/trace_test.go:TestCallDetailShowsTraceID`, `TestCallDetailWithoutTraceID`; `internal/testportal/config/load_test.go` | unit |
| Test receiver | `internal/telemetry/otlptest/receiver_test.go:TestReceiverTraces`, `TestReceiverLogs`, `TestReceiverMetrics`, `TestReceiverStatus`, `TestReceiverBlackhole` | unit |
| Overhead: CPU per call-second, allocations and heap at 200 live calls with media, telemetry off / on / collector black-holed / refused (results in `telemetry-design.md` §7) | `test/e2e/otel_bench_test.go:TestOTelBench` (tag `otelbench`, `make otel-bench`, nightly) | benchmark |

## Test portal

The browser test portal (`cmd/gossip-testportal`, ADR 0031, runbook
[`test-portal.md`](test-portal.md)) is test tooling, not part of the edge; its suites prove
the portal itself. The test plan with every test name is in
[`test-portal-design.md`](test-portal-design.md) §9; the guard mutants (M10–M29) are in
`scripts/mutation-guards.txt`.

| Suite | What it covers | Where | Level |
|---|---|---|---|
| Unit | start-up guards, login, sessions, CSRF, rate limit, security headers and banner, callback and media-upgrade signatures, offer decision, media modes, A-law, WAV decoding (`FuzzDecodeWAV`), browser relay, edge client, re-push, store bounds and redaction, results export and its drift test against `spike-checklist.md` §5, import rules | `internal/testportal/...`, `cmd/gossip-testportal`, `test/simtrunk/plan`, `test/simtrunk/cmd/gossip-simtrunk` (run by `make race` and CI `test`) | unit |
| Go end-to-end | the edge, portal and simulated trunk (`gossip-simtrunk`) binaries, each run as its own process on loopback: login and lockout, trunk push, outbound echo, busy, no answer, cancel, far-end hang-up, the three inbound policies, re-push on a new boot id, a badly signed callback not applied, guided export | `test/testportal` (build tag `testportal`, `make testportal-e2e`, CI `testportal`) | smoke |
| Browser | Playwright (Chromium, fake microphone) against the three binaries: login, CSRF, dial form validation, a live call in browser mode (call actions keep the audio, double click, focus across polls), call detail timeline, Talk only in browser mode, checks export, no page wider than a phone; plus a node test of the audio worklet's latency cap | `test/testportal/browser/*.test.cjs`, run by `TestBrowser` (skipped without `node` and `playwright` unless `GOSSIP_TESTPORTAL_REQUIRE_BROWSER=1`, as in CI) | smoke |

## Known gaps

- Jitter buffer depth, 20 ms pacing and comfort silence are proven by unit and integration
  tests only; the e2e tests only see their effect (audio arrives, levels are right).
- NAT latching (trunk media from a source other than its SDP address) is proven in
  `internal/rtp` with real sockets; the simulated trunk cannot send from another port.
- Consumer CPS budget, `transport_error` and `internal_error` endings, and the TCP reset
  `not_sent` row are unit-level only.
- Inbound drain (`in_drain`) is not e2e; inbound calls refused by the consumer's channel
  quota are covered by `TestScenarioMixedTenants` only.
- The default 30 s no-RTP and 4 s dial budgets are only checked as configuration defaults;
  e2e uses short values.
- Periodic RTCP (every 5 s) is unit-level; e2e checks the closing SR + BYE.
