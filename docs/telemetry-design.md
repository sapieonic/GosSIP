# OpenTelemetry design

Status: design for the OTLP integration (branch `claude/otel-telemetry`), 2026-12-12. Decisions
are in ADRs 0032 (export), 0033 (logs), 0034 (span shape), 0035 (sampling) and 0036 (number
masking); this note holds the detail they point to: the span and event model (§2), the metric
gap analysis (§3), export health (§4), how Mimir names are computed (§5), the Grafana layout
(§6), the performance budget (§7) and the test plan (§8). Operator-facing text belongs in
`docs/operations.md` §13, consumer-facing text in `docs/consumer-guide.md`.

## 1. Summary

| Signal | Path | Default |
|---|---|---|
| Metrics | the existing meter provider: Prometheus page (unchanged) **and** a periodic OTLP reader | OTLP off; on with `OTEL_ENABLED=true` unless `OTEL_METRICS_EXPORTER=none` |
| Logs | one slog handler fanned out to stdout JSON and to the OTel log SDK | stdout on (`GOSSIP_LOG_STDOUT`); OTLP as metrics, `OTEL_LOGS_EXPORTER` |
| Traces | tracer provider, parent-based ratio sampler (1.0), our bounded batcher, OTLP/HTTP | as metrics, `OTEL_TRACES_EXPORTER` |

Everything goes over OTLP/HTTP with protobuf to `OTEL_EXPORTER_OTLP_ENDPOINT`, under one
resource (`service.name`, `service.version`, `service.instance.id` = boot id,
`deployment.environment[.name]`, `host.*`). With `OTEL_ENABLED` unset nothing changes. Every log
record also carries the build version as the attribute `version`, in both sinks, so stdout
lines shipped by a host agent can be filtered by release like OTLP records.

## 2. Span and event model

Span names are a closed set. Attribute keys are the log field names (ADR 0034 §5). All spans
use the instrumentation scope `github.com/sapieonic/gossip`. One value differs from its log
field: span `sip_call_id` is the Call-ID's local part only, the text before the first `@`, at
most 64 bytes of printable UTF-8 (ADR 0036 item 5), for our own (outbound) Call-IDs, and a
fingerprint (`h-` and 16 letters a-p, HMAC-SHA256 under a per-process key) for a trunk's
(inbound) Call-ID or a local part with seven digits in a row (ADR 0040); log lines keep the
full Call-ID.

### 2.1 Spans

| Span | Kind | Parent | Starts | Ends | Attributes | Owner |
|---|---|---|---|---|---|---|
| `METHOD route` (e.g. `POST /v1/calls`) | SERVER | extracted `traceparent` (and `tracestate` up to 512 bytes), else root | control middleware, before auth | response written | `http.request.method`, `http.route`, `http.response.status_code`, `request_id` (the client's only when hex, UUID or ULID of at most 64 characters, ADR 0035 item 6), `consumer` (after auth), `error.type` = API error code on 4xx/5xx | `internal/control` |
| `call` (outbound) | INTERNAL | the `POST /v1/calls` span | `Manager.Dial` registers the call (after limits, before INVITE) | `finish` / `endPre1xx` | start: `call_id`, `sip_call_id` (local part), `consumer`, `trunk_id`, `direction`, `to_masked`, `from_masked`; end: see §2.3 | `internal/session` |
| `call` (inbound) | SERVER | root | `AcceptInbound` | `finish` | as outbound plus `did_masked` | `internal/session` |
| `sip.invite` (outbound) | CLIENT | `call` | INVITE handed to the dialog layer | 2xx ACKed, final non-2xx, `Canceled`, transport error or dial timeout | `sip_call_id` (local part), `sip_status` (final), `q850`, `transport` (udp/tcp) | `internal/session` |
| `sip.invite` (inbound) | SERVER | `call` | `AcceptInbound` | our final response ACKed / sent (refusal) | `sip_call_id` (fingerprint), `sip_status` (what we sent) | `internal/session` |
| `sip.invite` (router refusal) | SERVER | root, at most 5/s (bursts of 20) | `inbound.Router.Route` | refusal sent | `consumer` (or `none`), `trunk_id` (or `none`), `result` (`no_trunk`, `no_did`, `draining`, a limit), `sip_status`, `did_masked` | `internal/inbound` |
| `inbound.offer` | CLIENT | `call` | each offer POST attempt | response or failure | `attempt`, `outcome` (`answered`, `invalid`, `refused`, `timeout`, `error`), `http.response.status_code`, `server.address` | `internal/callbacks` |
| `callback.deliver` | CLIENT | the call's span context (carried with the event and in the outbox) or root (always for `edge-started`) | each attempt | response or failure | `event`, `call_id` (not for `edge-started`), `consumer`, `attempt`, `outcome` (`delivered`, `retry`, `dropped`), `reason`, `http.response.status_code`, `server.address` | `internal/callbacks` |
| `media_ws.connect` | CLIENT | `call` | each upgrade (first and reconnects) | 101 or failure | `call_id`, `reconnect` (bool), `outcome` (`open`, `refused`, `timeout`, `error`), `http.response.status_code`, `server.address` | `internal/ws` |
| `recording.finalise` | INTERNAL | `call` | recorder close | file completed in the spool | `bytes`, `duration_ms`, `truncated` | `internal/recording` |
| `recording.upload` | CLIENT | `SpoolItem.TraceParent`, else root | each S3 PUT attempt | stored or failed | `call_id`, `consumer`, `attempt`, `bytes`, `outcome` (`ok`, `failed`), `error.type` | `internal/recording` |
| `trunk.check` | INTERNAL | the request's server span | `POST /v1/trunks/{id}/check` probe | probe outcome | `trunk_id`, `kind` (options/register), `result` | `internal/trunks` |
| `journal.recover` | INTERNAL | root | `App.recoverDialogs` with ≥ 1 entry | recovery done | `calls`, `bye_ok`, `bye_refused`, `bye_challenged`, `bye_failed`, `recordings_pending`, `left_for_next_start` | `internal/app` |
| `call.recover` | INTERNAL | `journal.Entry.TraceParent` (the crashed call's span), link to `journal.recover` | each recovered entry | BYE done and callback queued | `call_id`, `consumer`, `direction`, `bye` (`ok`, `refused`, `challenged`, `failed`) | `internal/session` |

Not traced: RTP and media frames (never per packet), OPTIONS probes and REGISTER on their timers
(ADR 0034 §10), the ops listener, `GET /v1/health`, the dialog layer below the actor.

### 2.2 Events

| Span | Event | When | Attributes |
|---|---|---|---|
| `call` | `sip.invite.sent` | INVITE handed to the layer (outbound) / received (inbound, at span start) | — |
| `call` | `sip.ringing` | first 180/183 | `sip_status` |
| `call` | `sip.answered` | 2xx received (outbound) / our 200 sent (inbound) | — |
| `call` | `sip.ack` | ACK sent (outbound) / received (inbound) | — |
| `call` | `media_ws.open` | the media socket is up | `stream_id` |
| `call` | `media_ws.lost` | the socket dropped mid-call (ADR 0027) | `reason` |
| `call` | `media_ws.resumed` | a reconnect completed (socket alive) | `reconnects` |
| `call` | `rtp.started` | the RTP stream starts (at answer; silence or the fallback clip until consumer audio) | — |
| `call` | `rtp.first_in` | first trunk audio frame forwarded by the bridge | — |
| `call` | `rtp.first_out` | first consumer audio frame queued for the trunk (sent on the pacer's next 20 ms ticks) | — |
| `call` | `recording.started` | recorder attached | — |
| `call` | `sip.cancel.sent` / `sip.cancel.received` | CANCEL sent / caller cancelled | `ending` / — |
| `call` | `sip.bye.sent` / `sip.bye.received` | BYE sent / received | `ending` / `q850` |
| `call` | `call.ended` | teardown | `status`, `reason` |
| `sip.invite` | `sip.challenge` | 401/407 answered with credentials | `sip_status` |
| `sip.invite` | `sip.provisional` | each distinct 1xx code (at most 8) | `sip_status` |
| `sip.invite` | `sip.final` | final response | `sip_status`, `q850` |

`rtp.first_in` and `rtp.first_out` come from a hook on `media.BridgeConfig`
(`OnFirstFrame func(direction string)`), called at most once per direction from the bridge's
goroutine behind an atomic flag; it adds the event (span methods are safe for concurrent use)
and records `sip_setup_to_first_audio_seconds`. `sip.challenge` needs the dialog layer to report
a challenge: `dialog.InviteParams.OnChallenge func(code int)`, called from the layer's goroutine
and forwarded to the span the same way.

### 2.3 Attributes set at the end of `call`

`status`, `reason`, `ended_by`, `answered`, `ending`, `sip_status`, `q850`, `ring_ms`,
`talk_ms`, `pdd_ms` (outbound, first 18x), `answer_delay_ms`, `first_audio_ms`, `codec`,
`recording` (bool), `rtp_packets_in`, `rtp_packets_out`, `rtp_loss_ratio`, `rtp_max_jitter_ms`,
`media_ws_losses`, `media_ws_reconnects`. A call that failed before any 1xx also gets
`code` (the API error code) and `transport` (as on the `call failed before any provisional
response` line). Span status: Error when `status` is `failed` or `reason` is
`internal_error`, with the reason as the description; otherwise unset.

The same new fields are added to the `call ended` line: `pdd_ms`, `answer_delay_ms`,
`first_audio_ms`, `rtp_loss_ratio`, `rtp_max_jitter_ms`, `media_ws_losses`,
`media_ws_reconnects`, `rtp_packets_in`, `rtp_packets_out`, and `trace_id` / `span_id` through
the logger (ADR 0033).

### 2.4 Context propagation

| Where | In | Out |
|---|---|---|
| Control API | `traceparent`, `tracestate` extracted by the tracing middleware | `X-Gossip-Trace-Id` response header (32 hex), on every response while tracing is on |
| Callbacks, inbound offers, media WebSocket upgrade | — | `traceparent` (+ `tracestate`) injected by the egress `RoundTripper` from the request context; never overwrites one already set; not signed |
| Callback outbox (`callbacks.Pending`) | `traceparent` field (optional) | restored callbacks continue the call's trace |
| Recording spool item | `traceparent` field (optional) | uploads and recording callbacks continue the call's trace |
| Journal entry | `traceparent` field (optional) | `call.recover` continues the crashed call's trace |
| Test portal | — | `traceparent` on its control requests; shows the trace id on the call page |

`telemetry.FormatTraceParent(trace.SpanContext) string` and
`telemetry.ParseTraceParent(string) (trace.SpanContext, bool)` are the one codec for the stored
fields; an empty or invalid value is a root.

## 3. Metric gap analysis

Against `docs/metrics.md` (41 metrics). "Exists" means the measurement is already available;
new metrics are added only where the brief's question cannot be answered today. Every new metric
is a row in `internal/telemetry/table.go` and appears in `docs/metrics.md`. Labels come from the
existing closed set only (`consumer`, `direction`, `trunk`, `result`, `outcome`, `event`,
`reason`, `limit`, `component`, …); `trunk` is bounded by `MAX_TRUNKS` per consumer.

### 3.1 Brief items

| Question (brief §2.E) | Exists? | Metric | Kind | Unit | Labels | Buckets | Recorded |
|---|---|---|---|---|---|---|---|
| Post-dial delay (INVITE → first 18x) | no (only `ring_ms` in a log line, which runs from answer back to ringing) | `sip_post_dial_delay_seconds` | Histogram | `s` | `consumer`, `trunk` | 0.25, 0.5, 1, 2, 3, 4, 6, 8, 12, 20, 30 | session actor, first 180/183 of an outbound call |
| Answer delay (INVITE → 2xx) | no | `sip_answer_delay_seconds` | Histogram | `s` | `consumer`, `direction`, `trunk` | 1, 2, 3, 5, 8, 12, 20, 30, 45, 60, 90, 120 | session actor at answer (outbound: 2xx received; inbound: our 200 sent) |
| Setup time to first audio | no | `sip_setup_to_first_audio_seconds` | Histogram | `s` | `consumer`, `direction`, `trunk` | as answer delay | bridge hook: INVITE → first trunk audio frame on the consumer's socket |
| Media socket connect time | no | `sip_media_ws_connect_seconds` | Histogram | `s` | `consumer`, `result` (`ok`, `failed`) | 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 3 | session, each socket dial (reconnects included) |
| Per-call loss ratio | no (`sip_rtp_packets_lost_total` is an aggregate) | `sip_call_rtp_loss_ratio` | Histogram | `1` | `consumer`, `direction`, `trunk` | 0.001, 0.0025, 0.005, 0.01, 0.02, 0.03, 0.05, 0.1, 0.2, 0.5 | call end, answered calls with ≥ 50 expected packets: lost / (received + lost) |
| Per-call max jitter | no (`sip_rtp_jitter_seconds` holds samples, not per-call maxima) | `sip_call_rtp_max_jitter_seconds` | Histogram | `s` | `consumer`, `direction`, `trunk` | the jitter buckets | call end; `RTPReporter` keeps the maximum of its samples |
| Per-call media socket losses | no (`sip_media_ws_reconnects_total` counts reconnects, not calls) | `sip_call_media_ws_losses` | Histogram | `{loss}` | `consumer`, `direction` | 0, 1, 2, 3, 5, 10 | call end, answered calls |
| Callback delivery latency | **yes**: `sip_callback_delivery_seconds` (queue → 2xx, retries included) | — | | | | | |
| Callback attempts | no (`sip_callbacks_retried_total` counts failed attempts, not attempts per callback) | `sip_callback_attempts` | Histogram | `{attempt}` | `consumer`, `event`, `outcome` (`delivered`, `dropped`) | 1, 2, 3, 4, 6, 8, 12, 16, 24 | dispatcher, at each callback's final outcome |
| Consumer endpoint latency per attempt | no | `sip_callback_attempt_seconds` | Histogram | `s` | `consumer`, `event`, `result` (`ok`, `failed`) | the latency buckets | dispatcher `send` |
| Offer response time | no (only `sip_inbound_offer_timeouts_total`) | `sip_inbound_offer_seconds` | Histogram | `s` | `consumer`, `outcome` (`answered`, `invalid`, `refused`, `timeout`, `error`) | 0.05, 0.1, 0.25, 0.5, 0.75, 1, 1.5, 2, 3, 4, 6 | session, offer result (first send → result) |
| Recording upload duration | no | `sip_recording_upload_seconds` | Histogram | `s` | `consumer`, `result` (`ok`, `failed`) | 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300 | uploader, each attempt |
| Recording size | no | `sip_recording_size_bytes` | Histogram | `By` | `consumer` | 64 KiB, 256 KiB, 1 MiB, 4 MiB, 16 MiB, 64 MiB, 256 MiB, 1 GiB | uploader, each upload stored |
| OTel export health | no | §4 | | | | | |

### 3.2 Needed by the Grafana dashboard and rules

| Need | Exists? | Metric | Kind | Unit | Labels | Recorded |
|---|---|---|---|---|---|---|
| OPTIONS outcome and round trip | partly (`sip_trunk_up` is the state only) | `sip_trunk_probes_total` | Counter | `{probe}` | `consumer`, `trunk`, `result` (`ok`, `timeout`, `rejected`, `error`) | trunk prober, each scheduled or manual OPTIONS |
| | | `sip_trunk_probe_seconds` | Histogram | `s` | `consumer`, `trunk`; buckets 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 4 | prober, OK responses |
| Channels in use vs quotas | in use: **yes** (`sip_calls_active`); quotas: no | `sip_channel_limit` | Gauge | `{channel}` | `consumer`, `limit` (`reserved`, `max`; `global` with consumer `none`) | set at start from the configuration |
| Process start, fds, goroutines, heap over OTLP | only as Prometheus collectors (`process_*`, `go_*`), which the OTLP reader does not see | `gossip_process_start_time_seconds` (`s`), `gossip_process_open_fds` (`{fd}`), `gossip_process_max_fds` (`{fd}`), `gossip_go_goroutines` (`{goroutine}`), `gossip_go_memory_heap_bytes` (`By`) | Gauge | | `consumer` (always `none`) | read at collection time (procfs, `runtime/metrics`) |

### 3.3 Existing metrics: changes

- Units of `sip_trunk_up`, `sip_drain_state`, `sip_registration_state` (`1` → `{state}`) and
  `gossip_build_info` (`1` → `{info}`), so Mimir does not add `_ratio` (§5). Names, labels,
  values and the Prometheus page are unchanged.
- Everything else is used as it is. Already answered and not duplicated: trunk state
  (`sip_trunk_up`, `sip_trunks`), registration (`sip_registration_state`,
  `sip_register_failures_total`), call outcomes (`sip_calls_ended_total`,
  `sip_invites_total`, `sip_final_responses_total`), drain (`sip_drain_state`), callbacks
  (`sip_callbacks_*`), recordings (`sip_recording_*`), media (`sip_rtp_*`, `sip_media_ws_*`).

### 3.4 Not added

- Per-call MOS or R-factor: needs a model and RTCP XR; loss and jitter maxima answer "did it
  sound bad" for now.
- A metric per SIP response on REGISTER: failures by reason exist and state is a gauge.
- Anything labelled by call, number, IP, URL, DID or request id (forbidden, §3.5).

### 3.5 Bounded labels

The allowed label keys are the `Label*` constants in `table.go`; a test fails on any key outside
`consumer, direction, result, code, trunk, reason, transport, event, route, method, outcome,
limit, status, state, version, go_version, component`, and the meter refuses to build a table
row with a forbidden key (`call_id`, `sip_call_id`, `request_id`, `trace_id`, `to`, `from`,
`did`, `number`, `ip`, `addr`, `url`): mutation guard M33. Label values stay bounded by the
existing folding (`codeLabel`, `methodLabel`, trunk ids bounded by `MAX_TRUNKS`, closed enums).

## 4. Export health

| Metric | Kind | Unit | Labels | Meaning |
|---|---|---|---|---|
| `gossip_otel_exported_total` | Counter (observed) | `{item}` | `consumer` (`none`), `component` (`traces`, `logs`, `metrics`) | spans, log records and metric data points accepted by the endpoint |
| `gossip_otel_dropped_total` | Counter (observed) | `{item}` | `consumer`, `component`, `reason` (`queue_full`, `export_failed`, `shutdown`) | items lost |
| `gossip_otel_export_failures_total` | Counter (observed) | `{request}` | `consumer`, `component`, `reason` (`timeout`, `rejected` (4xx other than 429), `unavailable` (429, 5xx, connection), `other`) | failed export requests, after the exporter's retries |
| `gossip_otel_queue_items` | Gauge | `{item}` | `consumer`, `component` (`traces`, `logs`) | items waiting in the batcher |

They are read from `(*telemetry.OTel).Stats()` at collection time (a new table kind,
`ObservedCounter`, shown as a Prometheus counter), so the exporters never call into `Metrics`;
they exist only while OTLP is on. Warning lines: `telemetry export failing` (`component`,
`reason`, `failures`, `dropped` since the last line, `error` without header values, with the
endpoint as scheme and host and at most 200 bytes of the collector's answer) and `telemetry
dropping` (`component`, `reason`, `dropped`; for `queue_full` and `shutdown` drops), together
at most once a minute per component, and `telemetry export recovered` after the first success
that follows. Alert rules: `GossipTelemetryExportFailing` (failures for 15 minutes) and
`GossipTelemetryDropping` (any drop in 15 minutes), in both the Prometheus file and Grafana.

## 5. Mimir names

Mimir translates OTLP metric names with `prometheus/otlptranslator` and its default
`UnderscoreEscapingWithSuffixes` strategy. GosSIP computes the same thing in
`telemetry.OTLPName(Def)`:

```go
namer := otlptranslator.MetricNamer{WithMetricSuffixes: true, UTF8Allowed: false}
name, _ := namer.Build(otlptranslator.Metric{Name: d.Name, Unit: d.Unit, Type: typeOf(d.Kind)})
// Counter, ObservedCounter → MetricTypeMonotonicCounter; UpDown → MetricTypeNonMonotonicCounter;
// Gauge → MetricTypeGauge; Histogram → MetricTypeHistogram (+ _bucket, _sum, _count).
```

Rules that matter (checked on v1.0.0): `_total` is added to monotonic counters once (an
existing `total` token is removed first, so `sip_invites_total` stays as it is); `s` adds
`seconds` and `By` adds `bytes` unless the name already has that token; a braced unit adds
nothing; a **gauge** with unit `1` gets `_ratio` (hence §3.3); up-down counters get nothing;
histograms with unit `1` get nothing. Labels are escaped the same way, and resource attributes
promoted by the stack become labels (`service_name`, `deployment_environment`); Mimir also sets
`job` (= `service_name`, no namespace is set) and `instance` (= `service.instance.id`, the boot
id).

The rule GosSIP keeps: **the Mimir name of every metric equals its Prometheus name.**
`TestOTLPNamesEqualPrometheusNames` computes `OTLPName` for every table row and fails on any
difference; a new metric must pick a unit and name that satisfy it (counters end in `_total`,
seconds in `_seconds`, bytes in `_bytes`, no unit `1` on gauges). `docs/metrics.md` shows both
names side by side and lists the labels Mimir adds. The alert-rule test runs the Grafana rules
against these names (§6.1).

Histograms reach Mimir as classic histograms (`_bucket`/`_sum`/`_count`); if the stack turns on
OTLP-to-native-histogram conversion, the queries must change, and the dashboard test pins the
classic form.

## 6. Grafana layout

`grafana/` follows the consumer's layout: `README.md`, `terraform/` (its own root module and
state key), `dashboards/gossip-overview.json`, `rules/gossip-rules.yaml` (the rules as data, read
by Terraform with `yamldecode` and by the Go tests), and `grafana_test.go`. Nothing is applied
from CI.

### 6.1 Alert rules

Every rule of `deploy/prometheus/gossip-alerts.yml` has one Grafana-managed counterpart (uid
`gossip-<kebab name>`, field `source: <AlertName>`), on the OTLP names, selecting
`service_name=~"gossip(-.+)?"` (Terraform variable `gossip_service_name_regex`) through the token
`__SEL__` in each expression. Groupings keep `service_name` and drop `instance` (a new boot id
at each restart). Severity: `page` → `critical`, `warn` and `info` → `warning`. Labels:
`severity`, `deployment` (templated from `service_name`: `-Staging` → `staging`,
`-Dedicated` → `dedicated`, else `production`, the consumer's template), `service` = `gossip`,
`component` = the group. Annotations: `summary`, `description`, `runbook_url` →
`docs/operations.md` §6 anchor, `dashboard_url`.

Rules that cannot be translated name for name:

| Prometheus rule | Grafana rule |
|---|---|
| `GossipDown` (`up == 0`) | `gossip-not-reporting`: `gossip_build_info` present in the last 7 days and absent in the last 10 minutes, per `service_name` |
| `GossipUnplannedRestart` (`process_start_time_seconds` changes) | more than one boot id (`instance`) for one `service_name` and `version` of `gossip_build_info` in 30 minutes |
| `GossipFileDescriptorsNearLimit` (`process_*`) | `gossip_process_open_fds / gossip_process_max_fds` |
| `GossipUDPReceiveBufferErrors`, `GossipClockOffset`, `GossipSpoolDiskFilling` (`node_*`) | the same PromQL on `node_exporter` series shipped by a host agent, selected by `var.node_selector`, created only when `var.host_rules_enabled` (default `false`) |

Two rules are new in both files: `GossipTelemetryExportFailing` and `GossipTelemetryDropping`
(§4). Routing: the module defines the labels above and, only with `var.manage_routing = true`
(default `false`), a contact point and the stack's notification policy, because the policy is a
singleton that another module (the consumer's) may already own on a shared stack.

Tests (`go test ./grafana/...`, run by `make test`): every expression, after `__SEL__` is
replaced, uses only OTLP names and labels that exist (`telemetry.CheckExpr` over
`telemetry.OTLPSeries()` plus the promoted labels); every Prometheus alert has exactly one
Grafana rule with the same severity mapping, `for` and threshold, and every Grafana rule
without a `source` is in the allowed list of new rules; uids are unique; groupings keep
`service_name`; the `deployment` template text is pinned; the rendered rules are written as a
Prometheus rule file for `promtool check rules` in CI.

### 6.2 Dashboard: "GosSIP — Overview" (uid `gossip-overview`)

Variables: `prom`, `loki`, `tempo` (datasources), `environment` (`deployment_environment`),
`service_name` (All = `gossip(-.+)?`, kept equal to the Terraform default by the test),
`consumer`, `trunk`, `call_id` (text box). Every Prometheus query carries
`service_name=~"$service_name"`; 1m minimum step and 5m windows for the 60 s export.

| Row | Panels |
|---|---|
| Calls | active calls by direction; calls ended per minute by status and direction; answered share; calls refused by limit; final responses by code (outbound) |
| Call setup | post-dial delay p50/p95 by trunk; answer delay p50/p95 by direction; setup to first audio p95; media socket connect p95 and failures; pre-1xx failures by reason |
| Trunks | trunk up (state timeline per trunk); registration state; OPTIONS probes by result; OPTIONS round trip p95; REGISTER failures by reason; trunks by state per consumer |
| Capacity | channels in use vs reserved and maximum per consumer; global in use vs `global`; CPS refusals |
| Media quality | per-call loss ratio p50/p95 by trunk; per-call max jitter p95; jitter samples p95; packets lost per second; media socket losses per call; frames dropped; reconnects by result; foreign and invalid RTP; underruns |
| Callbacks and offers | delivered, retried, dropped per minute by event; delivery latency p95; attempts per callback p95; attempt latency p95; offer response time p95 by outcome; offer timeouts |
| Recordings | uploads, failures, give-ups; upload duration p95; recording size p50/p95; spool files and bytes; truncated |
| Control API | requests by route and code; latency p95 by route; auth failures by reason; idempotency hits |
| Drain and process | drain state; restarts (boot ids per version); open fds vs limit; goroutines; heap; panics by component |
| Telemetry export | exported, dropped (by reason), failures (by reason) per component; queue depth |
| Find a call | Loki logs `{service_name=~"$service_name"} \| call_id="$call_id"` (OTLP structured metadata); Tempo search `{ resource.service.name =~ "$service_name" && span.call_id = "$call_id" }`; a link from each log line's `trace_id` to Tempo; exemplars on every latency histogram panel link to Tempo |

The dashboard test checks every query's metric names and labels against the OTLP names, the
`service_name` selector on every query (Prometheus, Loki and TraceQL), the datasource variables,
the uid, and that every metric added in §3 appears on at least one panel.

## 7. Performance budget

- Nothing on the RTP or media path: no span, event or log per packet; the bridge's first-frame
  hook is one atomic compare-and-swap per direction per call.
- The call actor adds about 20 span operations per call (start, events, attributes, end), each a
  few hundred nanoseconds; when the call is not sampled the span is non-recording and attribute
  building is skipped (`span.IsRecording()`).
- Queues are fixed size (4096 spans, 4096 log records); enqueue never blocks; with the collector
  down the process holds at most the two full queues (about 10 MB) and sends one failing request
  per batch interval and signal.
- Targets (benchmark §8): CPU per call-second with telemetry on to a local receiver within 5 %
  of telemetry off at 200 concurrent calls; with an unreachable collector, the same CPU bound
  and no heap growth over 10 minutes (heap after GC within 10 MB of the start).

### 7.1 Measured (`make otel-bench`)

Method: `test/e2e/otel_bench_test.go:TestOTelBench` runs the edge as a child process (so its
CPU and heap are measured alone) with `cmd/gossip`'s logger (JSON lines at info) and OTLP
defaults (queues 4096, batches of 512, spans every 5 s, logs every 2 s, metrics every 60 s,
10 s request timeout, every call sampled). The parent places outbound calls through the
simulated trunk at 10 per second, each answered and held 20 s with RTP both ways (the fake
consumer echoes the trunk's audio back over the media socket), so 200 calls are live. After a
60 s warm-up (long enough for the OTLP queues to fill when the collector is down) it measures
a 60 s window: process CPU (user + system, `getrusage`) divided by the integral of live calls
(call-seconds, sampled every second), heap allocations (`runtime/metrics`) per call started,
and heap after GC at the start, every 15 s and at the end. Modes: `off`; `on` to the
in-process receiver `otlptest`; `blackhole` (the receiver accepts and never answers);
`refused` (a closed port). Two rounds, modes interleaved, on 4 vCPUs, Go 1.27.5, 12 December
2026:

| Mode | Live calls | CPU per call-second | vs off | Allocs per call | KB allocated per call | Heap after GC, start → end (max) | OTLP dropped in window |
|---|---|---|---|---|---|---|---|
| off | 201 | 4555 µs | — | 48 829 | 4 586 | 43.4 → 42.8 MB (44.2) | 0 |
| on | 201 | 4628 µs | +1.6 % | 49 366 | 4 746 | 52.1 → 48.4 MB (52.5) | 0 |
| blackhole | 201 | 4633 µs | +1.7 % | 49 173 | 4 664 | 53.1 → 55.0 MB (56.3) | 3 280 |
| refused | 201 | 4617 µs | +1.4 % | 49 239 | 4 725 | 52.2 → 53.9 MB (56.2) | 3 159 |

Reading it:

- **CPU.** All three modes are within the 5 % budget (means of two rounds). The machine was
  not idle (other test suites ran; load average 4–7), and the two `off` rounds differed by
  12 % (4825 and 4285 µs), more than any mode's overhead, so the figures bound the overhead
  rather than measure it: per round, `on` was +6.6 % and −4.0 %, the black hole +5.3 % and
  −2.4 %. The edge spends about 4.6 ms of CPU per call-second (0.9 of a CPU for 200 calls),
  nearly all of it media: RTP at 50 packets per second each way, the jitter buffer and the
  media socket.
- **Allocations.** Telemetry adds about 540 allocations (+1.1 %) and 160 KB (+3.5 %) per
  call of about 20 s: the spans, their events and attributes, the OTLP log records and their
  encoding. With the collector down the encoding is still paid for each batch that is tried.
- **Memory with the collector down.** The heap is about 10–12 MB above `off`: the two full
  queues (4 096 spans and 4 096 log records, `OTLP queued` ≈ 4 300–4 900 at the end) and the
  batch in flight, as the bound above says. It does not grow: within the window it moved by
  +1.9 and +1.7 MB and stayed under its 56.3 MB maximum (heap samples are noisy by a few MB
  with 200 calls of buffers in flight); everything beyond the queues is dropped and counted
  (`queue_full`, about 55 items per second here). `on` keeps nothing (`queued` < 60).

Re-run with `make otel-bench` on an idle host before changing the defaults; the nightly job
runs it in report-only mode (shared runners are noisier than the budget).

## 8. Test plan

| Level | What |
|---|---|
| Unit | config parsing and refusals (exit-2 lines, `_FILE`, http only to loopback, unknown sampler, `GOSSIP_LOG_STDOUT=false` without OTLP logs); resource attributes and deployment derivation; endpoint path joining; sampler choice; traceparent codec; batcher (never blocks, counts drops, flushes within the deadline, counts shutdown drops); stats; `OTLPName` for every row; label allowlist; masking table |
| Package | control middleware (extract, header, span name, no path); callbacks and offer spans per outcome and injection; ws connect span; session spans and events per call outcome (answered, busy, no answer, pre-1xx failure, cancel, ring timeout, stream lost and reconnect, inbound accept, reject, caller cancel, fallback) with in-memory exporters; no phone number in any attribute; recording and journal spans and stored `traceparent`; log bridge severity, trace ids on stdout and OTLP, redaction to the receiver |
| E2E (`test/e2e`, in-process OTLP receiver `internal/telemetry/otlptest`) | an outbound and an inbound call against the simulated trunk and fake consumer: metrics, logs and the full trace arrive, linked by trace id; the consumer's `traceparent` is continued and returned; callbacks and the media upgrade carry `traceparent`; the receiver down (refusing, then black-holing) changes nothing for calls, and drops are counted; a restart with a journal entry produces `call.recover` in the old trace |
| Grafana | rules and dashboard against OTLP names; rules file and Terraform rules in step; `terraform fmt -check` and `terraform validate` in CI |
| Benchmark | `make otel-bench`: soak harness, 200 concurrent calls, telemetry off / on to the local receiver / on to an unreachable collector; CPU per call-second, allocations, heap |
| Mutation | M30 switch off ⇒ no exporter; M31 no secret in OTLP logs; M32 no number in span attributes; M33 bounded label set; M34 enqueue never blocks; M35 plain HTTP only to loopback |
