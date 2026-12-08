# 0018. Failure mapping: precedence of local causes, Q.850 and SIP codes

- Status: Accepted
- Date: 2026-12-08
- Deciders: lead

## Context

Brief §4 lists SIP codes and Q.850 causes side by side without an order, and real trunks send
conflicting pairs (Indian carriers often send 503 or 480 with Q.850 17 for a busy subscriber).
Consumers need one deterministic `status`/`reason` per call.

## Decision

Apply in order; the first match wins:

1. **Edge or consumer caused the end** (DELETE, ring timeout, max duration, no RTP, session
   expiry, socket lost or unavailable, drain deadline, transport or internal error). The 487 or
   crossing 200 that follows does not change the outcome. Ring timeout gives `no_answer`/
   `ring_timeout`, not `canceled`. A 200 crossing our CANCEL is ACKed and BYEd and reported as
   `canceled` (DELETE) or `no_answer` (ring timeout) with `answered: false`.
2. **Far-end BYE after answer** is always `completed`, whatever its Q.850 cause.
3. **401/407** after our credentials: `failed`/`auth_rejected`.
4. **Informative Q.850 cause** wins over the SIP code. Generic causes 16, 31 and 127 are ignored.
5. **SIP code** table, then class defaults: 3xx, other 4xx and other 6xx → `failed`/`refused`;
   5xx → `failed`/`carrier_congestion`.

Before any 1xx, `POST /v1/calls` fails synchronously: no response → `not_sent` (504),
401/407 → `auth_rejected` (502), 429 or 503 with Retry-After → `rate_limited` (429), anything
else → `refused` (502), with the rule 3–5 outcome in `details`. No callbacks for such calls.

## Consequences

- One pure function, table-tested by every row of `api/fixtures/failure-mapping.json`.
- Additions beyond §4 (more causes and codes, extra reasons) are listed in
  `api/failure-mapping.md` §6.

## References

- Brief §4.
- `api/failure-mapping.md`, `api/fixtures/failure-mapping.json`.
- `docs/research/prior-art.md#PA-14` (CANCEL and 487 races).
