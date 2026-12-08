# 0025. Media socket failure, back-pressure and hold

- Status: Accepted; the "no reconnect" decision is superseded by
  [0027](0027-reconnect-media-websocket.md)
- Date: 2026-12-08
- Deciders: lead

## Context

The media WebSocket (ADR 0005) can close, fail or back up mid-call, and the trunk can put the
call on hold. Prior art offers reconnect grace periods, XON/XOFF frames and separate hold
timeouts. Each adds contract surface and states.

## Decision

- **No reconnect in v1.** If the socket closes (any code, from the consumer) or fails mid-call
  (no pong for 10 s, a write blocked over 5 s, TCP reset), the edge sends BYE and the call ends
  `completed`/`stream_lost`/`ended_by: system`. If the socket cannot be opened at answer
  (connect error, upgrade refused, 401, 3 s timeout), the edge sends BYE at once:
  `completed`/`stream_unavailable`, `answered: true`, talk time about 0. A deliberate hang-up
  is `DELETE /v1/calls/{id}`.
- **No back-pressure frames in v1.** Edge to consumer: a 1 s queue of media frames, drop oldest,
  counted; `start`, `dtmf`, mark echoes and `stop` use a priority lane and are never dropped.
  Consumer to edge: a play-out queue capped at 2 s of audio, drop oldest, counted.
- **Hold.** While the trunk has the call on hold (`sendonly`, `inactive` or `c=0.0.0.0` towards
  us) the 30 s no-RTP timer is suspended and no media frames flow to the consumer.
  `max_duration` always applies. On a no-RTP timeout the BYE carries
  `Reason: Q.850;cause=16;text="media_timeout"`.

## Consequences

- Simple, predictable outcomes; consumers must keep sockets healthy and pace roughly in real
  time (bursts up to 2 s are fine).
- Reconnect, back-pressure frames and a hold event can be added later in a new contract version.

## References

- `docs/research/prior-art.md#PA-10` (no-RTP and hold timeouts), `#PA-11` (WebSocket framing, back-pressure open point), `#PA-3` (hold detection).
- `docs/research/library-evaluation.md` §5 (write timeouts close the connection; drop-oldest queue).
- `api/asyncapi.yaml`, `api/failure-mapping.md` §2.
