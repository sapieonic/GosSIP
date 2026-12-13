# 0035. Trace sampling: parent-based ratio, every call by default

- Status: Accepted
- Date: 2026-12-12
- Deciders: lead, product owner (brief: "default all calls")

## Context

One edge carries at most a few hundred concurrent calls (`GOSSIP_GLOBAL_CHANNELS`) and a few
calls a second. Each call yields about ten spans (ADR 0034), so tracing every call is a few
hundred spans a minute: cheap for the process and for Tempo. Calls are the thing operators
investigate one at a time, usually because a consumer reported one; a sampled-out call is a
call that cannot be looked at. A call's spans are created over minutes on several goroutines
(the actor, the callback dispatcher, the uploader, after a restart the recovery), and every one
of them must make the same decision, or Tempo shows half a call.

Consumers may send a `traceparent` with their own sampling decision.

## Decision

1. `OTEL_TRACES_SAMPLER` accepts `always_on`, `always_off`, `traceidratio`,
   `parentbased_always_on`, `parentbased_always_off` and `parentbased_traceidratio`
   (default); `OTEL_TRACES_SAMPLER_ARG` is the ratio for the two ratio samplers, 0 to 1,
   default `1.0`. Anything else (including `jaeger_remote` and `xray`) refuses to start.
2. **Default: parent-based, ratio 1.0.** Every call is traced unless its consumer's
   `traceparent` says not sampled, in which case GosSIP follows the consumer: the trace is the
   consumer's, and half a trace is worse than none. A consumer that samples its own traces but
   wants every call traced at the edge needs the operator to set `traceidratio` (which ignores
   the parent's flag).
3. **One decision per call.** Only roots are sampled by ratio: the control API's server span
   (or the inbound `call` span), the router's refusal span, `journal.recover`, and an upload or
   callback whose stored span context is missing. Every other span is a child of the call's span
   context, which is carried in memory and persisted with the callback outbox, the recording
   spool item and the journal entry (ADR 0034), so the parent-based sampler gives children the
   call's decision even hours later or after a restart. `traceidratio` decides from the trace
   id, so the same trace gets the same answer wherever it is evaluated.
4. **Logs and metrics are never sampled.** Log records carry the trace id whether or not the
   trace was sampled (it still correlates with the consumer's logs); exemplars only come from
   sampled spans.
5. **Guidance** (`docs/operations.md` §13): keep 1.0 on an edge; lower the ratio (for example
   `0.2`) only when Tempo ingestion cost matters more than the ability to look at any call, and
   then rely on `call_id` in logs for the rest. `always_off` keeps trace ids in logs and
   headers without exporting spans.

6. **Untrusted parent, accepted risk.** *Amended by ADR 0041: a request that does not
   authenticate now gets a new root span with the incoming `traceparent` as a span link only;
   the text below describes the behaviour before that change.* The control API extracts `traceparent` and
   `tracestate` before authentication (the span must cover the whole request, 401s included),
   so any client that reaches the listener can choose the trace id and force the sampled flag
   on or off for its request and, for `POST /v1/calls`, for the call it starts. With the
   default ratio of 1 that changes nothing in volume: every call is sampled anyway, and
   forcing "not sampled" only hides the caller's own call from Tempo (its logs keep the trace
   id). An operator who lowers the ratio below 1 should have the gateway in front of the
   control API strip `traceparent` and `tracestate` from clients that are not trusted to make
   sampling decisions. The input is bounded: a `tracestate` longer than 512 bytes (all its
   header lines together) is dropped before extraction, and the span's `request_id` is the
   client's `X-Request-Id` only when it is shaped like an id (hex, a UUID or a ULID, at most
   64 characters), else a fresh server id (the response and logs still echo the client's).

## Consequences

- Every call is in Tempo by default, and a consumer's unsampled trace stays unsampled across
  the edge.
- A ratio below 1 samples whole calls, never parts of one.
- No tail sampling at the edge (it would hold whole calls in memory); a collector can do it if
  ever needed.

## Alternatives considered

- **Plain `traceidratio` by default.** Ignores consumers' decisions and splits their sampled-out
  traces into edge-only fragments.
- **Sampling by outcome** (keep failures, sample successes). Needs the outcome before the first
  span is exported, which ADR 0034's early child spans rule out; a collector's tail sampling
  can do this.
- **A lower default ratio.** Saves little at an edge's volume and loses the call someone asks
  about.

## References

- No prior art applies: `docs/research/prior-art.md` covers SIP and RTP behaviour, not trace
  sampling.
- `docs/research/library-evaluation.md` §9 (OTel Go SDK samplers).
- ADR 0032 (export), 0034 (span shape).
- OpenTelemetry specification, "General SDK configuration" (`OTEL_TRACES_SAMPLER`).
