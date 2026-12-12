# 0034. Spans: one call span with short child spans

- Status: Accepted
- Date: 2026-12-12
- Deciders: lead (brief: "Traces, never per RTP packet")

## Context

A call is the unit operators investigate: "why did call X fail, ring so long, sound bad, or
miss its hangup?". Today that means joining log lines by `call_id` and `sip_call_id`. Tracing
should give one timeline per call, continue the consumer's own trace (it sends
`POST /v1/calls`, receives callbacks and opens the media socket for us), and link to logs.

Facts that shape the spans:

- A span is exported only when it **ends**. Calls last minutes, sometimes hours
  (`max_duration`); a call span is invisible in Tempo until the call is over.
- A crash (SIGKILL, OOM, panic outside the actor) loses every span that has not ended. ADR 0030
  recovers such calls at the next start from the journal.
- `POST /v1/calls` returns at the first 1xx; the call continues on the call actor (ADR 0020),
  outside any request context.
- Tempo search works on span attributes (TraceQL `{ span.call_id = "call_…" }`) and trace ids;
  span names should be few and stable.
- REGISTER and OPTIONS run on timers for every trunk: OPTIONS every `interval_s` (10 s at the
  least), REGISTER at about half the granted expiry (PA-8).

## Decision

1. **One `call` span per call, from its start to its teardown, plus short child spans for
   every exchange with another system.** The call span holds the outcome as attributes and the
   milestones as events; the child spans each end within seconds, so they are exported while
   the call is still up and survive a crash. Not "a dial span plus a linked call span": the
   child `sip.invite` span already is the dial span, and putting the call in the same trace
   (not a linked one) keeps the consumer's trace whole.
2. **Outbound call** (trace = the consumer's `traceparent`, or a new trace):

   ```text
   POST /v1/calls                    SERVER    control API, ends with the response (201 at first 1xx)
   └─ call                           INTERNAL  Dial registers the call → teardown
      ├─ sip.invite                  CLIENT    INVITE sent → 2xx ACKed, or final failure, CANCEL done, timeout
      ├─ callback.deliver            CLIENT    one per attempt (ringing, answer, hangup)
      ├─ media_ws.connect            CLIENT    one per upgrade, reconnects included
      ├─ recording.finalise          INTERNAL  spool file closed and completed
      └─ recording.upload            CLIENT    one per S3 attempt, possibly minutes or a restart later
         └─ callback.deliver         CLIENT    the recording callback
   ```

   The call span outlives its parent; that is valid and Tempo shows it.
3. **Inbound call** (no `traceparent` exists in SIP; each call is a new trace):

   ```text
   call                              SERVER    INVITE matched to a DID → teardown (root)
   ├─ sip.invite                     SERVER    INVITE received → our final response ACKed (or refused)
   ├─ inbound.offer                  CLIENT    one per offer POST attempt; the consumer continues the trace
   ├─ callback.deliver, media_ws.connect, recording.*   as outbound
   ```

   An INVITE refused by the router before a call exists (no DID, draining, a limit) gets only a
   short root `sip.invite` SERVER span with the refusal as attributes. These are roots a sender
   chooses to cause, so the router rate-limits them with a token bucket (5 a second, bursts of
   20): a scanner's flood of INVITEs cannot fill the span queue and push out call spans. Every
   refusal is still answered, logged and counted in `sip_invites_total{result}`; the spans
   left out are not counted separately (the counter already shows the flood). The masked called
   number (a parse per candidate trunk) is worked out only for a span that records.
4. **Events.** On `call`: `sip.invite.sent`, `sip.ringing`, `sip.answered`, `sip.ack`,
   `media_ws.open`, `media_ws.lost`, `media_ws.resumed`, `rtp.started`, `rtp.first_out`, `rtp.first_in`,
   `recording.started`, `sip.cancel.sent`, `sip.cancel.received`, `sip.bye.sent`,
   `sip.bye.received`, `call.ended`. On `sip.invite`: `sip.challenge` (401/407, auth retried),
   `sip.provisional` (each distinct 1xx code, at most 8), `sip.final` (the final response).
   `rtp.first_in` is the first trunk audio frame the bridge forwards; the bridge reports it once
   through a hook (one atomic flag per direction), and nothing per packet is ever traced.
   `rtp.started` is the RTP stream starting at answer (the pacer sends silence from its first
   20 ms tick once the trunk's address is known, or the fallback clip); `rtp.first_out` is the
   first consumer audio frame queued for the trunk, reported by the same bridge hook, which the
   pacer sends on its next ticks. Hooking the first packet the pacer writes would mean a
   callback in `internal/rtp`'s send loop for an instant that is always within one frame of
   `rtp.started`; the consumer's first audio is the moment that differs per call and that
   operators ask about ("the caller heard nothing for three seconds").
5. **Attributes.** The keys are the log field names, so one name works in TraceQL and LogQL:
   `call_id`, `sip_call_id`, `consumer`, `trunk_id`, `direction`, at start; at the end
   `status`, `reason`, `ended_by`, `answered`, `sip_status`, `q850`, `ending`, `ring_ms`,
   `talk_ms`, `pdd_ms`, `answer_delay_ms`, `first_audio_ms`, `codec`, `recording`,
   `rtp_packets_in`, `rtp_packets_out`, `rtp_loss_ratio`, `rtp_max_jitter_ms`,
   `media_ws_losses`, `media_ws_reconnects`. Numbers only masked (`to_masked`, `from_masked`,
   `did_masked`, ADR 0036). Never IP addresses, URLs, paths or tokens. HTTP spans use the
   semantic-convention keys `http.request.method`, `http.route`, `http.response.status_code`,
   `server.address` (the host of the configured URL, left out when it is an IP literal) and
   `error.type`. Span status is Error for a call that ends `failed` or `internal_error`, and
   for an HTTP exchange that fails (5xx served, or a client attempt that did not get a 2xx).
6. **Control API.** One SERVER span per request, named `METHOD route` (`POST /v1/calls`,
   `unmatched` when no route matched), parented on the extracted `traceparent`; attributes
   `request_id`, `consumer`, route, method, status. The response carries
   `X-Gossip-Trace-Id: <32 hex>` next to `X-Request-Id` (documented in `api/openapi.yaml`).
   `GET /v1/health` gets no span (polled by monitors) but still continues an incoming trace id
   in its header. The ops listener (`/metrics`, `/healthz`, `/readyz`) is never traced.
7. **Callbacks and media sockets.** `callback.deliver` per attempt: `event`, `attempt`,
   `outcome` (`delivered`, `retry`, `dropped`), `reason`, `http.response.status_code`. The
   call's span context travels with the callback (and through the outbox store, ADR 0028), so
   late and restored callbacks still join the call's trace. `media_ws.connect` per upgrade:
   `reconnect`, `outcome`, `http.response.status_code` on a refused upgrade.
8. **Recording.** `recording.finalise` (bytes, duration, truncated) when the call closes its
   recorder; `recording.upload` per attempt (bytes, attempt, outcome); the spool item stores the
   call's `traceparent`, so uploads after a restart stay in the call's trace.
9. **Crash recovery.** The journal entry stores the call span's `traceparent` (ADR 0030). At
   start-up `journal.recover` (INTERNAL, root) covers the recovery; each recovered call gets a
   `call.recover` span **parented on the stored span context** (so the crashed call's trace
   gets its ending) and linked to `journal.recover`, with the BYE outcome and the callback.
10. **REGISTER and OPTIONS: metrics, not spans.** A trunk probed every 10 s and re-registered
    every few minutes would produce a root trace each time; with 50 trunks per consumer that is
    thousands of near-identical traces an hour that crowd out calls in Tempo and in its quota.
    Their state, outcome and latency are metrics (`sip_trunk_up`, `sip_registration_state`,
    `sip_register_failures_total`, and the new `sip_trunk_probes_total` and
    `sip_trunk_probe_seconds`), and failures are logged. Only an operator's
    `POST /v1/trunks/{id}/check` traces its probe (`trunk.check`, a child of the request).
11. **Span names are a closed set** (the list above), never built from ids, numbers or URLs.

## Consequences

- Tempo shows a call's setup, callbacks and media socket as they happen, and the whole call
  with its outcome when it ends; after a crash the trace still has its setup spans and gets a
  `call.recover` span instead of a `call` span.
- A long call's `call` span arrives up to `max_duration` after its children; Tempo joins them
  by trace id. Searching for live calls is not a Tempo job (`GET /v1/calls/{id}`, metrics).
- Per call: one `call` span with up to about 20 events, one `sip.invite`, a few
  `callback.deliver` and `media_ws.connect`; nothing per packet.
- The callback outbox, the recording spool and the journal each gain one optional field
  (`traceparent`); older files without it still load.
- `X-Gossip-Trace-Id` is a contract addition (a response header, additive).

## Alternatives considered

- **Only a long call span.** Nothing in Tempo until the call ends, and a crash loses the whole
  trace.
- **A dial span plus a call span in a separate, linked trace.** Splits the consumer's trace in
  two and makes Tempo's trace view show half a call; links are harder to follow than parents.
- **Periodic "call progress" spans** (one per minute). Many spans per call for little
  information; the metrics already show live state.
- **Spans for every OPTIONS and REGISTER.** See item 10.

## References

- `docs/research/prior-art.md#PA-8` (registration refresh and OPTIONS cadence) and
  `#PA-10` (no-RTP timeouts: why media health is a call summary, not a per-packet signal).
- ADR 0020 (call actor), 0027 (reconnect), 0028 (outbox), 0030 (journal), 0032 (export),
  0035 (sampling), 0036 (masking).
- `docs/telemetry-design.md` §2 (the span and event model in full).
