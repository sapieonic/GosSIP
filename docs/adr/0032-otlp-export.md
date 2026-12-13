# 0032. OpenTelemetry export over OTLP, behind one switch

- Status: Accepted
- Date: 2026-12-12
- Deciders: lead, product owner (brief: "OpenTelemetry integration for Grafana Cloud")

## Context

GosSIP's 41 metrics are OpenTelemetry instruments built from one table
(`internal/telemetry/table.go`), but they leave the process only through the Prometheus page on
the ops listener. Logs are JSON lines on stdout. There are no traces, no W3C `traceparent` in
or out, and no resource identity (`service.name` and so on). The team's observability stack is
Grafana Cloud (Mimir, Loki, Tempo), which ingests OTLP; the first consumer (magick-agency)
already exports there with `OTEL_ENABLED` and the standard `OTEL_*` variables, and its
dashboards and alert rules select deployments by `service_name`.

Constraints: nothing may change for an operator who does not opt in; the Prometheus page and
its names must stay exactly as they are (alert rules and dashboards read them); telemetry must
never block the SIP or media paths, never grow without bound when the collector is down, and
never delay a restart beyond the existing stop budget (ADR 0013, `app.StopTimeout`).

## Decision

1. **One switch, off by default.** Nothing is exported unless `OTEL_ENABLED=true`. Then
   `OTEL_EXPORTER_OTLP_ENDPOINT` and `OTEL_SERVICE_NAME` are required; a missing or invalid
   value refuses to start with exit code 2, one line per variable, like every other
   configuration problem (`internal/config`). With the switch off no exporter, provider,
   propagator or goroutine is created, incoming `traceparent` is ignored and no trace id is
   returned: the binary behaves exactly as before (mutation guard M30).
2. **Variables** (read by `internal/config` only; the SDK's own environment reading is
   overridden by passing every option in code):

   | Variable | Default | Meaning |
   |---|---|---|
   | `OTEL_ENABLED` | `false` | the switch |
   | `OTEL_EXPORTER_OTLP_ENDPOINT` | — | base URL; `/v1/traces`, `/v1/metrics`, `/v1/logs` are appended to its path. `https://` required, `http://` only to a loopback host (a local collector or Alloy) |
   | `OTEL_EXPORTER_OTLP_HEADERS` (`_FILE`) | — | `k=v,k=v`, values percent-decoded; Grafana Cloud: `Authorization=Basic <base64 instance:token>`. Values are secrets: never logged, never in errors, never on any page |
   | `OTEL_EXPORTER_OTLP_PROTOCOL` | `http/protobuf` | the only accepted value; `grpc` and `http/json` are refused |
   | `OTEL_SERVICE_NAME` | — | `gossip` (production), `gossip-Staging`, `gossip-Dedicated`; any other name is a development deployment that the Grafana rules do not select |
   | `OTEL_RESOURCE_ATTRIBUTES` | — | extra resource attributes (`k=v,…`); cannot override the ones below |
   | `OTEL_METRIC_EXPORT_INTERVAL` | `60000` | milliseconds as the specification says (a Go duration such as `60s` is also accepted), 5 s to 10 min |
   | `OTEL_TRACES_SAMPLER`, `OTEL_TRACES_SAMPLER_ARG` | `parentbased_traceidratio`, `1.0` | ADR 0035 |
   | `OTEL_TRACES_EXPORTER`, `OTEL_METRICS_EXPORTER`, `OTEL_LOGS_EXPORTER` | `otlp` | `otlp` or `none`, per signal |

   Any other `OTEL_*` variable is ignored, and when the switch is off but other `OTEL_*`
   variables are set, start-up logs a warning naming them (`Config.Warnings`).
3. **Resource.** `service.name`; `service.version` = the build version; `service.instance.id`
   = the boot id (`boot_<ULID>`, ADR 0003), so a restart is a new instance;
   `deployment.environment.name` and its older spelling `deployment.environment` (Grafana
   Cloud promotes the latter to `deployment_environment`) = the value from
   `OTEL_RESOURCE_ATTRIBUTES` if given, else derived from the service name (`gossip` →
   `production`, `-Staging` → `staging`, `-Dedicated` → `dedicated`, anything else →
   `development`); `host.name`, `host.arch`, `os.type`; the SDK's `telemetry.sdk.*`.
   `service.namespace` is not set (Mimir would make `job` = `namespace/name`). The boot id is
   now created in `cmd/gossip` before the logger and passed to `app.New`.
4. **Exporters: OTLP/HTTP with protobuf only**, gzip, 10 s timeout per request, the exporter's
   retry limited to 15 s in total (1 s initial, 5 s maximum interval), the system roots, and an
   HTTP client of its own (never the consumer egress client, whose policy refuses loopback)
   that never follows a redirect, so the `Authorization` header cannot be re-sent to another
   URL (an https to http redirect would send it in clear); a 3xx fails the export.
   gRPC is not supported: Grafana Cloud's gateway is HTTP only and the gRPC exporters pull in
   the whole gRPC tree (`docs/research/library-evaluation.md` §9).
5. **Metrics.** A periodic OTLP reader is added to the *existing* meter provider: the same
   instruments, the same table; cumulative temporality; one export every
   `OTEL_METRIC_EXPORT_INTERVAL`, bounded by a 30 s timeout. The Prometheus page keeps its
   reader, its registry, its runtime collectors and its names (`WithoutTargetInfo`,
   `WithoutScopeInfo`, `UnderscoreEscapingWithoutSuffixes`). The resource goes on the meter
   provider; the Prometheus exporter does not show it. The four gauges with unit `1`
   (`sip_trunk_up`, `sip_drain_state`, `sip_registration_state`, `gossip_build_info`) get a
   unit annotation instead (`{state}`, `{info}`) so that Mimir does not add `_ratio`; their
   Prometheus names do not change (no suffixes there). A test pins that **every metric's
   Mimir name equals its Prometheus name**, computed with `prometheus/otlptranslator` as Mimir
   computes it; a new metric that would diverge fails the test. Exemplars (trace id on a
   histogram sample) come from the SDK's default trace-based filter wherever a histogram is
   recorded with a sampled span in its context; the Prometheus text format does not show them.
6. **Bounded batching, counted drops.** Spans and log records go through GosSIP's own batch
   processor (`internal/telemetry`): a bounded queue (4096 spans; 4096 log records), batches of
   up to 512, sent every 5 s (spans) or 2 s (logs) or when a batch is full, one export in
   flight per signal. Enqueueing never blocks: when the queue is full the new item is dropped
   and counted (`queue_full`). A failed export drops its batch and counts it
   (`export_failed`); what is still queued when the shutdown budget ends is counted
   (`shutdown`). The SDK's own batch processors are not used: they cannot count drops without
   the experimental self-observability feature (§9 of the library evaluation). Memory is
   bounded by the queues whatever the collector does; a collector that is down costs one
   failing request per batch interval.
7. **Export health** is reported as metrics (`gossip_otel_exported_total`,
   `gossip_otel_dropped_total`, `gossip_otel_export_failures_total`, `gossip_otel_queue_items`;
   `docs/telemetry-design.md` §4), visible on the Prometheus page even when OTLP is down, and as
   a `warn` line `telemetry export failing` at most once a minute per signal (with counts since
   the last one), then `telemetry export recovered`; items lost without a failed request
   (`queue_full`, `shutdown`) raise `telemetry dropping` within the same limit. SDK errors routed to the global
   `otel.ErrorHandler` are counted and logged the same way. The line's error names the
   endpoint by scheme and host only (the path may carry a tenant), quotes at most 200 bytes
   of the collector's answer, and has every header value scrubbed, including the decoded
   `id:token`, id and token of a `Basic` credential.
8. **Shutdown inside the existing budget.** `App.Stop` logs `stopped`, then shuts down the
   signals (logs first, so that line has the best chance; then traces; metrics last, with a
   final collection that carries the others' drops) with the deadline of its last step
   (`HTTPShutdownTimeout`, 5 s), which it shares with the HTTP servers. Each signal gets an
   equal share of what is left when its turn comes (time unused passes on), and each export
   request is bounded by that share, so a black-holed collector cannot let one signal spend
   the others' budget. GosSIP's batchers are stopped directly, even when the SDK provider
   returns early on an ended deadline: intake closes, the export in flight is cancelled and
   what is still queued is counted as `shutdown`, so no goroutine or request outlives the
   stop. `StopTimeout` and the compose `stop_grace_period` do not change.
9. **Propagation.** W3C Trace Context only (`traceparent`, `tracestate`); no baggage, which
   could carry a consumer's personal data. Extracted on the control API (ADR 0034), injected on
   every request to a consumer service (callbacks, inbound offers, media WebSocket upgrades) by
   a `RoundTripper` wrapped around the shared egress transport. `traceparent` is not part of
   the signature (api/signing.md); it is informational.
10. **No global state** except the OTel error handler: providers and the propagator are passed
    to the packages that use them, so tests can build several edges in one process.

## Consequences

- Grafana Cloud gets metrics, logs and traces under one resource, selected by `service_name`
  and `deployment_environment`; the Prometheus page, its names and its alert rules are
  unchanged, so operators can use either or both.
- Metric names in Mimir are the Prometheus names, checked by a test, so one PromQL works on
  both. Mimir adds `job` (= `service_name`), `instance` (= the boot id, a new value at each
  restart) and the promoted resource labels; rules group by `service_name`, not `instance`.
- `go_*` and `process_*` come from Prometheus collectors, not OTel instruments, so they are not
  exported over OTLP; the few the rules need are added as table gauges (`gossip_process_*`,
  `docs/telemetry-design.md` §3).
- New dependencies: the OTel trace and log SDKs, three OTLP/HTTP exporters, the slog bridge
  (all on otel v1.48.0; no gRPC exporter, though the trace exporter brings in
  `google.golang.org/grpc` indirectly through `go.opentelemetry.io/proto/otlp`). govulncheck covers them in CI.
- A unit annotation change on four gauges (metadata only; the Prometheus page shows no units).
  Accepted by the product owner on 2026-12-12.
- Telemetry can be lost (queue full, collector down, shutdown budget spent), and every loss is
  counted; it can never stall a call or a restart. With the collector black-holed, each signal
  has at most a third of the last stop step for its final export, so a slow but working
  collector may lose the tail of a busy signal at shutdown that a whole budget would have
  sent.

## Alternatives considered

- **gRPC as well as HTTP.** Doubles the exporter code paths and brings in gRPC for no target
  that needs it; a collector can translate if one ever does.
- **The SDK batch processors.** Simpler, but drops would be invisible (span processor) or
  would evict the *oldest* records silently (log processor).
- **Replacing the Prometheus page with OTLP.** Breaks existing scrapes and rules, and leaves
  no local view when the collector is down.
- **A sidecar collector only (scrape `/metrics`, tail stdout).** No traces, no trace ids on
  logs, and a second component to run on every edge host; the edge can still be pointed at a
  local Alloy over `http://127.0.0.1:4318` with this design.
- **SDK environment handling (`resource.WithFromEnv`, exporter env options).** Would let
  undocumented variables (`OTEL_EXPORTER_OTLP_TRACES_HEADERS`, `OTEL_BSP_*`) change behaviour
  outside `internal/config`'s validation and its `_FILE` secrets.

## References

- No prior art applies: `docs/research/prior-art.md` covers SIP and RTP behaviour of other
  servers; none of its sections concerns exporting telemetry.
- `docs/research/library-evaluation.md` §9 (OpenTelemetry Go modules, the batch processors,
  `otlptranslator`).
- ADR 0003 (boot id), 0013 (drain and stop budget), 0033 (logs), 0034 (spans), 0035
  (sampling), 0036 (phone number masking).
- `docs/telemetry-design.md`, `docs/metrics.md`, `docs/operations.md` §13.
- Consumer reference: magick-agency `docs/operations.md` (OTEL row) and `grafana/README.md`.
