# 0020. One goroutine per call owns the call state

- Status: Accepted
- Date: 2026-12-08
- Deciders: lead

## Context

A call receives inputs from many places at once: SIP responses and requests, the control API,
timers and the media path. Races such as "DELETE while a 200 arrives" or "ring timeout and 200
together" are where SIP code usually goes wrong. Mutexes spread over a call object make such
orderings hard to reason about and to test.

## Decision

- Each call has one **actor goroutine** that owns the state machine, timers and leases. All inputs
  arrive as events on one channel and are handled in one `select`. API commands carry a reply
  channel. No mutex guards call state; no other goroutine mutates it.
- The media hot path runs outside the actor: RTP reader, pacer, WebSocket writer and reader per
  call, connected by bounded drop-oldest queues. They send only state changes (media timeout,
  stream lost, hold) to the actor.
- Shared registries (calls, trunks, DIDs, idempotency) use `sync.RWMutex` around small maps and
  return copies. Limits use one mutex with tiny critical sections.

## Consequences

- Every race resolves in a single, testable order; unit tests drive the actor with synthetic
  events and a fake clock.
- One extra goroutine per call (cheap). A blocked actor would stall one call only; handlers never
  block on network I/O inside the actor.

## References

- `docs/research/prior-art.md#PA-14` (one serialised state machine per call).
- `docs/research/library-evaluation.md` §2.5 (sipgo's unbuffered transaction responses: never block in the callback), §5 (one writer goroutine per WebSocket).
- `docs/plan.md` §2.3.
