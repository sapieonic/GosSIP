# 0027. Reconnect the media WebSocket

- Status: Accepted
- Date: 2026-12-08
- Deciders: product owner, lead
- Supersedes: the "no reconnect" part of [0025](0025-media-socket-failure-backpressure-hold.md)

## Context

ADR 0025 ended a call as `stream_lost` as soon as its media WebSocket dropped. In practice a
consumer's socket drops for reasons unrelated to the call (a consumer pod restarted or was
rescheduled, a load balancer recycled a connection, a short network blip), and the caller
then hears a hang-up although both the trunk and the consumer are still fine. The product
owner decided that the edge must ride through such drops.

## Decision

- **Reconnect instead of ending the call.** When the socket drops after answer for any reason
  other than the edge's own `stop` (any close code from the consumer, 1000 included; ping
  timeout; a write blocked 5 s; TCP reset; control-lane overflow), the edge keeps the trunk
  leg up and redials the same `stream_url` with a freshly signed upgrade: at once, then after
  0.25 s, 0.5 s, 1 s and every 2 s, each attempt with the usual 3 s upgrade timeout.
- **Window.** It keeps trying for `GOSSIP_STREAM_RECONNECT_WINDOW` (default 10 s, at most
  300 s). `0` disables reconnect and restores 0025's behaviour. If the window passes, the
  edge sends BYE and the call ends `completed`/`stream_lost`/`ended_by: system` as before;
  `stream_lost` now means "the socket dropped and reconnecting failed within the window".
- **Alive, not just accepted.** *(Amended for go-live, after chaos testing.)* A reconnect is
  complete only when the new socket is **alive**: the consumer answered a ping or sent any
  frame. The edge pings as soon as a socket opens (then every 5 s), so a healthy consumer is
  alive within a round trip. Until then the window that started at the drop keeps running: a
  resumed socket that dies before it is alive (its ping times out, it is closed, …) is
  redialled within the same window, which is not renewed, and when the window passes without
  an alive socket the call ends `stream_lost` (`sip_media_ws_reconnects_total{result="failed"}`;
  `result="ok"` now counts alive sockets). Before this, an accepted upgrade counted as a
  reconnect and renewed the window, so a consumer whose reader had stalled (it accepts
  upgrades but never reads, so never answers pings) held the call for one ping timeout per
  reconnect: 6 × 15 s, about 90 s of dead air with the channel held. Now the dead time after a
  drop is at most the window; detecting the first drop of a silently dead socket still takes up
  to the pong timeout (10 s after the last ping), so the worst case is about 10 s + the window.
  Counting failures without media delivery was considered and rejected: media flows from the
  edge whether or not the consumer reads, and a consumer may legitimately send nothing, so the
  only proof that it reads is a pong or a frame.
- **Cap.** A call reconnects at most 5 times; the next drop ends it at once (`stream_lost`).
  This bounds a flapping consumer.
- **During the gap.** RTP keeps flowing: the trunk hears comfort silence; trunk audio and
  DTMF are dropped and counted (`sip_media_ws_dropped_frames_total{direction="to_consumer"}`);
  the play-out queue is flushed at the drop. The no-RTP timer, `max_duration`, session timers
  and recording carry on (the recording's consumer channel holds silence). A hang-up during
  the gap (DELETE, the trunk's BYE, a timer, drain) cancels the reconnect cleanly.
- **Resumed start.** The new socket's `start` frame carries the same `call_id` and call
  fields, a new `stream_id`, `resumed: true`, `previous_stream_id` (the socket that dropped)
  and `timestamp` = the media time reached. `sequence` is per socket and restarts at 1;
  `timestamp` is media time since the call's first `start` and carries on. Both new fields
  are optional and absent on a call's first socket, so v1 consumers that ignore unknown
  fields keep working; on the first socket `timestamp` stays 0.
- **Marks.** Marks still pending at the drop are echoed with `cleared: true` on the new
  socket right after `start`, in order. Every mark the edge received is echoed exactly once
  over the call; an echo already handed to the dropped socket is not repeated even if it was
  never delivered. (Corrected: a mark with no audio left before it at the drop is echoed with
  `cleared: false`; the current rule is in the [consumer guide](../consumer-guide.md), section 7.)
- **Hanging up.** Closing the socket is never a hang-up; consumers end a call with
  `DELETE /v1/calls/{id}` (already the rule).
- **Initial dial unchanged.** A socket that cannot be opened at answer still ends the call at
  once as `stream_unavailable`: at that point the consumer has never accepted the call's media,
  and retrying would only delay a clear failure (the trunk party would hear silence).
- **Metric.** `sip_media_ws_reconnects_total{consumer,result}` with `result` `ok` (a new socket
  was resumed) or `failed` (the window passed).

## Consequences

- A consumer restart or a network blip costs the caller up to a few seconds of silence instead
  of the call.
- Consumers must key per-call state by `call_id`, accept a second `start` for a live call on a
  new connection and handle it idempotently, and expect a gap in media `timestamp`s.
- A consumer that wants a call gone must DELETE it; a consumer that has lost track of a call
  will see a resumed `start` for it and may refuse the upgrade (the call then ends
  `stream_lost` after the window) or DELETE it.
- Calls whose consumer is gone for good now last up to the window longer before ending.

## References

- ADR 0025 (socket failure, back-pressure and hold), ADR 0005 (media WebSocket).
- `docs/research/prior-art.md#PA-11` (media WebSocket framing, marks and clear).
- `api/asyncapi.yaml` (**Reconnect**), `api/schemas/ws-start.json`,
  `api/fixtures/ws-start-resumed.json`, `api/failure-mapping.md` §2 rule 1.
