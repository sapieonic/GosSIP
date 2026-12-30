# 0044. The edge announces each start with an edge-started callback

- Status: Accepted (amends [0003](0003-in-memory-pushed-tables-and-boot-id.md): how a consumer learns of a
  new boot id)
- Date: 2026-12-30
- Deciders: product owner, lead

## Context

Trunks and DIDs live in the edge's memory only, and consumers push them again when the boot id
changes (ADR 0003). The consumer guide asked every consumer to poll `GET /v1/health` every 5 s to
notice. That is a permanent load and a loop to run in every consumer for something that happens
at a deploy or a crash, and still leaves up to 5 s after each restart in which dials get
`404 not_found` and inbound INVITEs are dropped.

The edge knows exactly when it has started, and it already has a signed, retried channel to every
consumer: the callback URL is a required setting. So it can tell them.

## Decision

1. **One event per consumer per start.** When a process has started, it sends every configured
   consumer one `edge-started` callback with `event`, `event_id`, `consumer`, `occurred_at` and
   `boot_id` (`api/schemas/callback-edge-started.json`). It is signed and retried like any
   callback: the same `event_id` and a new nonce per attempt, for up to 10 minutes; a 4xx other
   than 408 and 429 drops it. It has no `call_id`, `sequence` or other call field, and no
   `X-Gossip-Call-Id` header. It is always on; there is no setting for it.
2. **A hint, never state.** The receiver confirms with `GET /v1/health` and pushes when the boot
   id there is not the one it last pushed to. A late, repeated or lost event is then harmless.
3. **Sent last.** It is the last step of a successful start: after crash recovery (ADR 0030) and
   once the control API serves, so a push made from inside the callback handler works. A process
   that fails to start sends nothing. The final callbacks of recovered calls are queued before
   it but are delivered independently, so `edge-started` and a `hangup` with `edge_restart` may
   arrive in either order.
4. **Apart from the calls' callbacks.** The event has a queue of its own. It does not wait
   behind a call's callbacks, and one consumer that does not answer delays no other. It is not
   refused when the consumer's pending bound is reached: crash recovery may have filled it a
   moment before, and there is only ever one such event per consumer and process.
5. **Never persisted.** It does not go to the callback outbox (ADR 0028), and a shutdown gives up
   on it at once instead of spending the flush budget. Otherwise the next process would send a
   boot id that no longer exists. An event given up this way is not reported as a lost callback
   and does not make the shutdown unclean: the next start sends its own.
6. **No alert on a dropped one.** `GossipCallbacksDropped` leaves `event="edge-started"` out. A
   consumer that predates the event may refuse it with a 4xx, which would otherwise raise the
   alert at every deploy, and no call data is lost. The drop is still counted in
   `sip_callbacks_dropped_total{event="edge-started"}` and logged at warn level.
7. **Polling becomes a safety net.** Consumers push everything at their own start, on
   `edge-started`, and when a response shows a new `X-Gossip-Boot-Id` or a dial gets `404` for a
   trunk they pushed; one check every 5 minutes covers what all of those miss (consumer guide
   §5).

## Alternatives

- **Keep the 5 s poll.** It works, and needs no new event, but every consumer pays for it all day
  and it is slower than being told.
- **Persist trunks and DIDs on the edge.** Consumers would not have to push after a restart. But
  digest passwords would rest on the edge's disk, and the edge would hold a second copy of what
  the consumers own: a trunk changed or deleted while the edge was down would come back wrong.
  It would still need a push after the disk is lost. ADR 0003 stands.
- **The edge pulls the tables from a consumer endpoint at start.** The push API already exists;
  a pull adds an endpoint to every consumer that hands out trunk passwords.
- **A long poll or an event stream on the control API.** It needs a connection held open by every
  consumer, with its own reconnect logic: more to run than a webhook the consumer already serves.
- **Send it through the calls' queues with a made-up call id.** Less code, but it would be bound
  by the pending limits, be persisted by an outbox, and put a false call id in logs and traces.

## Consequences

- The window without trunks after a restart is normally the time of one callback and the pushes.
- The change is additive in v1. Receivers must answer 2xx to event names they do not know; the
  consumer guide now says so.
- A consumer behind several replicas gets the event on one of them. Pushing from one is enough,
  and pushing twice is harmless, as an identical `PUT` changes nothing.
- A consumer that is down for more than the 10 minutes loses the event. It pushes everything when
  it starts, so nothing depends on it.
- With several edge instances (ADR 0013) each announces its own boot id; a consumer would have to
  confirm with the instance that sent the event. That is left to the ADR for a second instance.

## References

- `internal/callbacks/announce.go`, `internal/app/app.go` (`announceStart`).
- No prior art applies: the event only concerns this edge's own memory-only tables.
- `api/openapi.yaml` (webhook `edge-started`), `docs/consumer-guide.md` §5.
