# 0028. Pluggable callback outbox

- Status: Accepted
- Date: 2026-12-08
- Deciders: product owner, lead

## Context

`ringing`, `answer`, `hangup` and `inbound-status` callbacks live in the dispatcher's memory.
If the process stops while a consumer's endpoint is down, the ones still queued or being
retried are lost (`docs/operations.md`, known limitation). `recording` callbacks already
survive: the recording spool keeps the callback until it is delivered or refused (ADR 0026).

The product owner decided that persisting call callbacks is **not needed now**, but the code
must make it a drop-in later (file, Redis, SQL) without touching the dispatcher.

## Decision

`internal/callbacks` has an outbox interface:

```go
type Store interface {
    Save(ctx context.Context, p Pending) error
    Delete(ctx context.Context, eventID string) error
    Load(ctx context.Context) ([]Pending, error)
}
```

`Pending` carries everything needed to send the event again: event id (the key), consumer,
call id, event name, sequence, the **resolved** callback URL, the encoded body exactly as sent
and signed, and the first-queued time. Signatures are not stored: every attempt is signed
afresh with the consumer's current secrets (api/signing.md).

- **What is stored:** events emitted with `Emit`. Events emitted with `EmitNotify` are not:
  their producer waits for the outcome and persists them itself (the recording spool); a
  done function cannot survive a restart, and storing them twice would send them twice.
- **Save** happens on the call's delivery goroutine before the first attempt, and before each
  back-off wait for the events queued behind the one being retried. `Emit` never touches the
  store, so a slow store delays only that call's deliveries, never a producer.
- **Delete** happens once the event is settled: delivered, or dropped for good (4xx,
  redirect, retries exhausted, unknown consumer). An event cut short by shutdown stays in the
  store.
- **Restore** (`Dispatcher.Restore`, called by `app.Start` before the recording uploader
  runs) loads the store and re-queues each event with its stored body, so with the **same
  event_id and sequence**, ordered by sequence per call. The call's next sequence is raised
  past the highest restored one, so a later event for the same call id (the recording
  callback re-emitted from the spool) never reuses a sequence, even when the `NextSequence` it
  passes to `BeginCall` is lower; `BeginCall` can only raise it further. Restored events get a fresh retry window and bypass the pending bounds.
  Duplicate event ids are skipped, malformed entries deleted.
- **Errors** from Save, Delete and Load are logged, counted (`Stats.StoreErrors`) and passed to
  an optional `StoreObserver` (metric hook); they never stop a delivery or the edge.
- **Default:** `NopStore`, which the dispatcher skips entirely (no extra work). `MemoryStore`
  exists for tests and as a reference implementation.
- **Wiring:** `app.Options.CallbackStore` (nil means `NopStore`). There is no configuration
  variable until a durable implementation exists.

## Consequences

- Behaviour and cost are unchanged by default; the known limitation in
  `docs/operations.md` stays until a durable store is plugged in.
- A durable store gives at-least-once delivery across restarts: an event delivered just
  before a crash, whose Delete did not land, is sent again with the same `event_id`.
  Consumers already deduplicate on `event_id` (consumer guide).
- A durable store holds callback URLs, which may carry consumer tokens, and event bodies with
  phone numbers: it must be protected like the spool.
- A second instance (ADR 0013) needs a store keyed or partitioned per instance; out of scope.

## References

- `internal/callbacks/store.go`, `internal/callbacks/outbox.go`,
  `internal/callbacks/store_test.go`.
- ADR 0026 (recording spool), ADR 0017 (signing), `docs/operations.md` §5.
- Prior art: no prior art applies. `docs/research/prior-art.md` does not cover callback delivery or persistence; the outbox follows the recording spool (ADR 0026).
