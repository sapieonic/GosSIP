# Live audio

GosSIP streams a call's audio over a WebSocket that **it** opens to your `stream_url` once the call
is answered. The SDK's media module takes that socket from your server and gives you typed events
and safe ways to send. The contract is [`api/asyncapi.yaml`](../../../api/asyncapi.yaml); section 7
of the [consumer guide](../../../docs/consumer-guide.md) explains it.

- `MediaCallRegistry` follows calls across reconnects. Use this one.
- `MediaSession` is a single socket, if you want to handle reconnects yourself.
- `playClip` plays a prepared clip in real time.

The SDK works with any socket shaped like the server side of the [`ws`](https://github.com/websockets/ws)
package, and does not depend on it.

## Set up

```ts
import { WebSocketServer } from 'ws';

const media = new MediaCallRegistry({
  logger,
  reconnectWindowMs: 10_000, // must match the operator's GOSSIP_STREAM_RECONNECT_WINDOW
});

const sockets = new WebSocketServer({
  noServer: true,
  maxPayload: 256 * 1024, // the default of ws is 100 MiB
  handleProtocols: (offered) => (offered.has(MEDIA_SUBPROTOCOL) ? MEDIA_SUBPROTOCOL : false),
});

server.on('upgrade', async (req, socket, head) => {
  socket.on('error', () => socket.destroy()); // without this, a reset during the check ends the process
  // 1. VERIFY THE SIGNATURE HERE, before the upgrade is completed: method GET, the full stream_url
  //    as you gave it to GosSIP (with wss:// and the query), an empty body, and the nonce check.
  if (!(await isSignedByGossip(req))) {
    socket.end('HTTP/1.1 401 Unauthorized\r\nConnection: close\r\n\r\n');
    return;
  }
  // 2. Complete the upgrade and hand the socket over in the same tick.
  sockets.handleUpgrade(req, socket, head, (ws) => media.accept(ws));
});
```

`isSignedByGossip` stands for the SDK's signature verification; see `api/signing.md` sections 5 and 6.
Points that matter for this module:

- Without the check anyone who can reach the URL can speak and listen as a call. The registry trusts
  the `call_id` in `start` **because** the connection was verified.
- `X-Gossip-Call-Id` is not signed. Use it for logging at most.
- GosSIP waits 3 s for the upgrade. A slow check at answer costs the call.

## Handle calls

```ts
media.on('call', (call) => {
  // Add listeners before you return. call.start has call_id, stream_params, from, to, ...
  call.on('audio', ({ audio }) => recogniser.write(audio)); // 160 bytes of A-law, every 20 ms
  call.on('dtmf', ({ digit }) => menu.press(digit));
  call.on('mark', ({ name, cleared }) => prompts.finished(name, cleared));
  call.on('interrupted', () => bot.pause());
  call.on('resumed', () => bot.repeatLastPrompt());
  call.on('ended', ({ cause, reason }) => bot.dispose());
});

media.on('orphan', ({ callId }) => gossip.hangup(callId)); // DELETE /v1/calls/{id}; 404 is fine

// In your callback handler, for `hangup` and `inbound-status`:
media.hangup(event.call_id, event.reason);
```

A listener that throws, or returns a promise that rejects, does not disturb the socket or the other
listeners. It is reported as an `error` event with code `listener_error`. No event needs a listener,
`error` included.

## Send

| Method | What it does |
|---|---|
| `sendAudio(audio)` | Sends A-law audio, cut into frames of at most 16000 bytes. All or nothing. |
| `sendMark(name)` | A checkpoint. One `mark` event follows for every mark that was `sent`. |
| `clear()` | Drops everything not played yet (barge-in). |
| `playClip(clip)` | Plays a prepared clip at the right pace. |

They never throw. The first three return `sent`, or why nothing was sent: `not_started`, `closed`, `empty`,
`invalid`, `too_large` or `backpressure`. Audio that was not sent is not kept.

**Two limits on audio.** The edge plays in real time and keeps at most **2 s** of unplayed audio per
call; beyond that it drops the *oldest*. `sendAudio` does not pace, so if you produce speech
faster than real time, hold it back while `call.queuedMs` is near 2000. If you go over, an `error`
event with code `playout_overflow` says so. Separately, when more than `maxBufferedBytes` (64 KiB, about 6 s)
waits in your own socket because the network is slow, `sendAudio` returns `backpressure`.

**Mark names** should be used once per call. Names starting with `gossip-sdk:clip:` are refused.

**There is no hang-up here.** Closing the socket, with any code, only makes the edge connect again. End
a call with `DELETE /v1/calls/{id}`.

### Clips

```ts
const playback = call.playClip(alaw); // 8000 Hz, mono, no WAV header
const { outcome, playedMs } = await playback.done; // never rejects
```

`outcome` is `played`, `cleared` (you called `clear()`), `cancelled` (`playback.cancel()`, which also
clears), `ended` (the socket dropped or the call ended) or `busy` (one clip at a time). `playedMs` is what the edge
has confirmed, so after an interruption you can go on with `alaw.subarray(playedMs * 8)`; up to about half a second is
heard twice.

Clips are sent 1 s ahead of play-out by default (`leadMs`). At most 1.8 s is ever unconfirmed, so even a network
stall followed by a burst cannot overflow the edge.

## When a socket drops

The edge keeps the call up and opens `stream_url` again, for up to its reconnect window. You see
`interrupted`, then `resumed` on the same `MediaCall`. Always in that order, also if the new socket is here
before the old one is known to be dead.

What happens to audio:

- **Audio you sent that was not played yet is dropped by the edge, not kept for the new socket.** The same goes
  for what was still in your own socket. The caller hears silence until you send again.
- What the caller says and dials in between is lost. `timestamp` goes on, with a gap.
- `sendAudio` returns `closed` in between.
- A clip ends as `ended`. It does not go on by itself.
- Every mark without an echo is reported at once with `cleared: true` and `source: 'sdk'`. The edge
  echoes the ones it had received on the new socket; the registry filters those out, so you see each mark once.
  The audio before such a mark may have been heard in part.

If the call has no socket for the whole window, the edge hangs up. The registry then waits a little longer than the
edge does:

| How the socket closed | Grace period |
|---|---|
| With a close handshake (any code but 1006) | window + 2 s |
| Without one (1006, or we gave up on a silent socket) | window + 17 s: the edge can need up to 15 s (its 5 s ping interval and 10 s pong timeout) to notice, and its window starts only then |

This is the fallback. Normally the `hangup` callback comes first, which is why `media.hangup()` matters.

## When a call ends

`ended` fires **once per `call_id`**, on the call and on the registry, from whichever comes first:

| `cause` | Meaning |
|---|---|
| `stop` | The edge said so on the socket. `reason` is its reason. |
| `hangup` | You reported the callback. This works before any socket has been seen; then the event comes on the registry only, with `call: null`. |
| `grace_expired` | No new socket in time. |
| `shutdown` | You called `media.close()`. |

A finished call is remembered for 5 minutes. A socket that arrives for it is closed and reported as `orphan`: the
edge may still have the call up, so delete it.

A call whose first `start` here has `resumed: true` comes from another replica, or from before a restart. It arrives
as a normal `call` event. Take it over, or delete it.

**Deploys.** On shutdown call `media.close()`. It closes the sockets with 1001, and the edge connects the calls
again, to a replica that is still running. Stop accepting upgrades first. A call reconnects at most 5 times.

## Logging

The module logs call ids, stream ids, codes and reasons. It never logs audio, message content, stream URLs,
stream parameters, tokens or phone numbers. The `cause` of an `error` event is the original exception, so
look before you log it.

## Tests

`npm test` covers the module with a fake socket. To run it against the real edge and the
simulated trunk (needs Go):

```sh
GOSSIP_MEDIA_EDGE_TEST=1 npx vitest run test/media/edge.test.ts
```
