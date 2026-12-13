# 0033. Logs to stdout, to OTLP, or both

- Status: Accepted
- Date: 2026-12-12
- Deciders: lead, product owner (brief: "Logs over OTLP")

## Context

GosSIP writes JSON lines (`log/slog`) to stdout; Docker keeps them and operators ship them with
their own agent (`docs/operations.md` §7). With OTLP export (ADR 0032) the same records can go to
Grafana Cloud Loki through the OTel log SDK, under the same resource as the traces and metrics
and with the trace context set on each record. If a host agent also ships stdout to the same
Loki, every line is stored twice.

The consumer (magick-agency) keeps plain JSON on stdout and lets *only* the SDK ship logs:
its logger deliberately has no second OTLP transport, because the SDK's instrumentation
already sends every record ("a `pino-opentelemetry-transport` target would ship each line a
second time"). Its stdout is for the container runtime, not for Loki.

Secrets are redacted today by `core.Secret`'s `LogValue`, `MarshalJSON` and `Format`; the stdout
handler is `encoding/json` based. The `otelslog` bridge converts `slog.KindAny` values by
reflection and copies string-kinded elements of slices and maps out unredacted
(`docs/research/library-evaluation.md` §9).

## Decision

1. **Two sinks, each with its own switch.**
   - stdout: `GOSSIP_LOG_STDOUT`, default `true`.
   - OTLP: on when `OTEL_ENABLED=true` unless `OTEL_LOGS_EXPORTER=none`.

   Default with the switch on: **both**. stdout stays the record of last resort (the collector
   or the network may be down, the queue may drop) and what `docker logs` shows during an
   incident; OTLP gives Loki records with trace ids and resource labels and needs no agent.
   An operator whose host agent already ships stdout to the same Loki turns one path off:
   `OTEL_LOGS_EXPORTER=none` (keep the agent) or `GOSSIP_LOG_STDOUT=false` (keep OTLP). Both
   paths carry the same fields, so queries work either way. `GOSSIP_LOG_STDOUT=false` without
   OTLP logs is refused at start-up (exit 2): the logs would go nowhere.
2. **One record, fanned out.** `telemetry.NewLogger` builds one `slog.Handler` that passes each
   record, after the level check (`GOSSIP_LOG_LEVEL`, shared), to the stdout JSON handler and
   to the OTLP handler. Neither can block the caller: stdout is a write to a pipe, as today; the
   OTLP side enqueues into the bounded batch processor (ADR 0032) and drops when full.
3. **Trace context on every record made inside a span**, in both sinks. The handler reads the
   span context from the record's `context.Context`; for loggers that live outside a request
   context (the call actor, ADR 0020) `telemetry.LoggerWithSpan(log, spanContext)` binds the
   call's span to the logger, so every call line carries it. stdout gains the fields
   `trace_id` and `span_id` (lower-case hex) whenever the span context is valid, sampled or not;
   OTLP records carry them in the record's trace fields. With the switch off there are no
   spans and the fields never appear.
4. **Severity.** slog levels map to OTel severity numbers by the bridge's offset (DEBUG 5,
   INFO 9, WARN 13, ERROR 17; levels in between keep their distance); the severity text is
   slog's level string. The body is the message; attributes keep their keys (groups as nested
   maps). The instrumentation scope is `github.com/sapieonic/gossip`.
5. **Redaction holds in both sinks.** Before a record reaches `otelslog`, the OTLP side resolves
   `LogValuer`s and converts every `KindAny` value that is not a primitive, `time.Time`,
   `time.Duration` or `error` to the JSON text the stdout handler would write for it (so a
   `[]core.Secret` becomes `["[REDACTED]"]`, exactly as on stdout). A test sends a
   `core.Secret` in every shape (attribute, slice, map, struct field, nested group, error text
   built with `%v`) through the OTLP path to an in-process receiver and fails if the secret's
   bytes appear in any payload (mutation guard M31). Telephone numbers and IP addresses stay
   where they already are in log lines and reach OTLP the same way; they are not added
   anywhere new (ADR 0036).
6. **Export-health lines are never lost silently.** The `telemetry export failing` warnings
   (ADR 0032) go to the fanned-out logger; when `GOSSIP_LOG_STDOUT=false` they are also written
   to stderr, since the path they report on may be the only one.

## Consequences

- The default ships nothing twice unless a host agent also ships stdout to the same Loki, and
  the operations guide says which switch to turn off in that case.
- `call ended` and every other call line can be found from a trace (`trace_id`), and a trace
  from a line, in Grafana; `docs/operations.md` §7 lists the new fields.
- Each record is encoded twice (JSON and OTLP) when both sinks are on; at the call rates of one
  edge (tens of lines per call) this is far below the 5 % CPU budget (benchmark in
  `docs/telemetry-design.md` §7).
- Records dropped by a full OTLP queue are still on stdout (when it is on) and counted.

## Alternatives considered

- **OTLP only once enabled** (the consumer's production shape without stdout). Loses the local
  record exactly when the collector is down, which is when it is needed.
- **stdout only, and a host agent ships it.** No trace context on records unless added as plain
  fields, a second component to run, and no resource identity; still possible with
  `OTEL_LOGS_EXPORTER=none`.
- **One three-way variable (`stdout`, `otlp`, `both`).** Clearer in one place, but
  `OTEL_LOGS_EXPORTER` is the standard name operators of the consumer already know, and
  stdout is a GosSIP concern.
- **Trust `otelslog`'s conversion.** Leaks secrets held in slices and maps (§9 of the library
  evaluation).

## References

- No prior art applies: `docs/research/prior-art.md` covers SIP and RTP behaviour; none of its
  sections concerns log shipping.
- `docs/research/library-evaluation.md` §9 (`otelslog` conversion).
- ADR 0007 (secrets never logged), 0020 (call actor), 0032 (export), 0034 (spans), 0036
  (numbers).
- `docs/operations.md` §7 and §13; magick-agency `packages/observability/src/logger.ts`
  (comment on the log transport).
