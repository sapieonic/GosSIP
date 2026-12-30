# 0046. No second dial for one request: expected boot id, and a 500 after the INVITE

- Status: Accepted (amends [0003](0003-in-memory-pushed-tables-and-boot-id.md): what the loss of the
  idempotency keys at a restart means for a repeated dial)
- Date: 2026-12-30
- Deciders: product owner, lead

## Context

A consumer that gets no answer to `POST /v1/calls` repeats it with the same `Idempotency-Key` and
expects the stored outcome, not a second call to the same person. Two gaps were left.

* **A restart.** Keys live in memory (ADR 0003). The consumer guide said to compare the boot id of
  `GET /v1/health` before repeating, but the edge can restart between that check and the request,
  and then the new process dials again.
* **A 500.** Only outcomes that follow an INVITE were stored, and `internal_error` was not one of
  them, because most are failures before the INVITE. A failure of the edge itself after the
  INVITE therefore released the key, and the repeat rang the phone again. A panic while the
  INVITE was being sent was even reported as `not_sent`, and one just after the first 1xx left
  the request without any answer and its key in progress for ever.

## Decision

1. **`X-Gossip-Expected-Boot-Id`** is an optional header of `POST /v1/calls`. When it is not the
   boot id of the process that answers: `409 idempotency_conflict` with
   `details.reason: boot_id_mismatch`. It is checked before the key is looked up, so nothing is
   dialled, nothing is stored, and the key stays unused. It is checked while draining too, and
   works without a key. A malformed value is a `400` like that of any other header; without the
   header nothing changes. Clients may send it with every dial or only with a repeat; its value is
   the boot id they knew before the first request, and a client that knew none does not repeat.
2. **The failure says whether an INVITE can be ruled out.** An `internal_error` of a dial has
   `details.reason: invite_maybe_sent` when it cannot, and `details.call_id` when there is a call.
   It has `invite_not_sent` when certainly no INVITE left: the client can then close the attempt,
   for which no callback will ever come. No reason means unknown, and covers what the control API
   cannot tell (a panic before it enters `Dial`, or in its middleware) and older edges.
   The mark is set by the code that knows: the call from the moment it hands the INVITE over,
   the control API from the moment it enters `Dial`. It is not derived from the error code, and
   `invite_not_sent` is not derived from the absence of the other mark: the call's code must say it.
3. **A marked outcome is stored** under the key like a `201`, so a repeat replays it. An
   `internal_error` with `invite_not_sent` is not stored, and the same key may dial.
4. **The edge ends the call it could not hand over.** The consumer takes a 500 for a failure and
   will not hang up. The call is cancelled or hung up, and its `hangup` callback
   (`internal_error`, ended by `system`) goes to the call's own URLs. This also holds when the call
   is fine and only its `201` could not be written (`EndFailed`).
5. **When in doubt, it was sent.** A panic while the INVITE is handed to the SIP stack counts as
   sent. The dialog is kept, sends its CANCEL without waiting for a 1xx that nobody may be reading,
   and the call ends with `internal_error`.
6. **The final callback is repeated rather than lost.** If a panic interrupts the end of a call, the
   end runs again. The callback counts as sent only once the dispatcher has taken it, and a repeat
   has the same `event_id`, by which consumers drop it. A lost one would leave the call open on their
   side for ever.

## Alternatives

- **Add `internal_error` to the stored codes.** One line, but the many failures before the INVITE
  would block their key for 24 h although nothing was sent.
- **Persist the keys on disk.** The key would have to be on disk before every INVITE, on the path of
  every dial, and a key whose process died before the outcome was known still has no answer to
  replay. Refusing the repeat needs no state.
- **Say only `invite_maybe_sent`, and let its absence mean "nothing was sent".** This is what this ADR
  said first. A client cannot tell that from an older edge that says nothing, so it had to keep the
  attempt open for good.
- **A new error code for the mismatch.** Clients already handle `idempotency_conflict` with a
  `details.reason`; a new code would say nothing more.
- **Put the boot id into the key by convention.** A key made for the old process is still an unknown
  key to the new one, which would dial.

## Consequences

- A consumer that repeats a dial only with the header cannot call twice for one request. It still does not learn whether the first request rang the phone before the restart; it must
  treat that attempt as unknown.
- **An older edge ignores the header**, and nothing in its answer says so. Clients keep the check of
  `GET /v1/health` before a repeat. They treat any 500 without a reason, which is all that such an
  edge sends, as a call that may have gone out.
- A marked 500 without `call_id` is possible when `Dial` itself panicked. The key is then used up
  although perhaps nothing was sent: a call not made is better than one made twice.
- A response without `X-Gossip-Boot-Id` is not the edge's. A proxy's 502 or 504 says nothing about the
  call, unlike the edge's `refused` or `not_sent`, and clients treat it as no answer.
- If the panic while the INVITE is handed to the SIP stack comes after it was sent, nobody reads that
  transaction. A callee that answers before the CANCEL reaches it may get no ACK and no BYE; its side then
  ends the call by itself (64\*T1, 32 s). Accepted: it needs a bug in a few lines and a crossed 200.
- A consumer can get a `hangup` for a call it only knows from the `call_id` of a 500.
- Mismatches are counted in `sip_control_idempotency_hits_total{outcome="boot_id_mismatch"}`.
- Guards M68 to M73 (`scripts/mutation-guards.txt`) cover the checks.

## References

- `internal/control/handlers_calls.go`, `internal/session/panics.go`, `internal/session/call_end.go`,
  `internal/sip/dialog/layer.go`.
- No prior art applies: the header concerns this edge's own memory-only keys. RFC 3261 §9.1 (a CANCEL
  waits for a provisional response) is knowingly not followed for a dialog whose sender panicked.
- `api/openapi.yaml` ("Idempotency", "POST /v1/calls outcomes"), `api/failure-mapping.md` §4,
  `docs/consumer-guide.md` §4.
