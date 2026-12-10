# 0024. Session timers: ask to be refreshed, refresh if a trunk insists

- Status: Accepted
- Date: 2026-12-08
- Deciders: lead

## Context

RFC 4028 session timers detect dead calls. The brief asks GosSIP to be the refreshed side.
Some trunks still make the edge the refresher (a 2xx with `refresher=uac` on our outbound call,
or an inbound INVITE with `refresher=uas`); RFC 4028 then obliges us to refresh, and the trunk
tears the call down if we do not.

## Decision

- Outbound INVITE: `Supported: timer`, `Session-Expires: 1800;refresher=uas`, `Min-SE: 90`.
  On 422 with `Min-SE: N`, retry once with N (capped at 7200 s; above that the call fails as
  `refused`).
- Inbound INVITE: `Session-Expires` below 90 gets 422 with `Min-SE: 90`; otherwise answer with
  `refresher=uac` (the trunk refreshes) unless the trunk demands otherwise.
- **When we are the refreshed side**: every re-INVITE or UPDATE resets the timer; with no refresh,
  send BYE at expiry − min(32 s, SE/3) and end the call `completed`/`session_expired`.
- **When a trunk insists that we refresh**: send a refresh at **SE/2** with the **same SDP** —
  UPDATE if the trunk's `Allow` lists UPDATE, otherwise re-INVITE. A failed refresh (timeout,
  481, 408) ends the call `completed`/`session_expired`; 491 is retried once after a random
  2–4 s. We do not reject such calls. The early BYE margin above is the refreshed side's only
  (RFC 4028 §10): as the refresher, with no successful refresh, we send BYE at the full interval,
  so the BYE does not race our own refresh in flight, and a refresh still outstanding then is
  dropped (its transaction terminated, a late 2xx not ACKed).
- No `Session-Expires` in the 200: no timer; the no-RTP timeout and `max_duration` cover dead
  calls.
- **RFC 4028 §9 for every request from the trunk**, the initial INVITE and its later re-INVITEs
  and UPDATEs alike: a trunk that does not list `timer` in `Supported` (or `Require`) gets no
  `Require: timer` in our 2xx and `refresher=uas`, so **we** refresh (a proxy inserted the
  header; the trunk cannot). A refresh from the trunk without `Session-Expires` keeps the
  running timer and echoes it in our 2xx (interval at least the request's `Min-SE`, same
  refresher); answering without it would turn the timer off at the trunk (§7.4).

Update (go-live review): the interval we ask for on outbound INVITEs is configurable,
`GOSSIP_SESSION_EXPIRES` (90–7200 s), and defaults to **600 s** instead of 1800 s. It is also
the bound on how long a timer-aware trunk keeps a leg up after the edge crashes without sending
BYE (`docs/operations.md`, "Edge crash"); 1800 s left orphaned legs up for about 15 minutes.

## Consequences

- Our dialog layer needs a small refresher (glare handling included), tested with simulated-trunk
  scripts for both roles.
- Which role real trunks take, and whether they use UPDATE or re-INVITE, is checked in the
  phase-0 spike.

## References

- `docs/research/prior-art.md#PA-2` (session timers), `#PA-3` (re-INVITE, glare, 491).
- `docs/research/library-evaluation.md` §2.6 item 7 (no session timers in sipgo), §8 (spike items).
