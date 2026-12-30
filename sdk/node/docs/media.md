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
import { STATUS_CODES } from 'node:http';
import { MEDIA_SUBPROTOCOL, MediaCallRegistry, verifyRequest } from '@magick-comms/gossip-sdk';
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
  // Every listener gets every upgrade. Leave those that are not for this path alone: do not even answer.
  if (req.url?.split('?')[0] !== '/media') return;
  socket.on('error', () => socket.destroy()); // without this, a reset during the check ends the process
  const refuse = (status: number): void => {
    socket.end(`HTTP/1.1 ${status} ${STATUS_CODES[status]}\r\nConnection: close\r\n\r\n`);
  };
  try {
    // 1. Verify the signature before anything else. `url` is the stream_url exactly as you gave it to
    //    GosSIP, so with wss:// and the query, whatever a proxy in between has made of it.
    const url = `wss://bot.example.com${req.url}`;
    const check = await verifyRequest({ method: 'GET', url, headers: req.headers, consumer, secrets, nonceStore });
    if (!check.ok) return refuse(check.httpStatus);
    // 2. Shutting down: refuse, so that the edge tries again and finds another replica.
    if (media.isClosed) return refuse(503);
    // 3. Complete the upgrade and hand the socket over, all in the same tick.
    sockets.handleUpgrade(req, socket, head, (ws) => media.accept(ws));
  } catch {
    refuse(503); // An error that leaves an async listener ends the process.
  }
});
```

**Does the server have other WebSockets**, of another carrier perhaps, or of a browser? Then the path check is what
keeps them alive. Node.js passes each upgrade to every `upgrade` listener, and a `401` written to a socket that
another listener has accepted breaks that call. If this is the only listener, answer 404 to other
paths instead (`return refuse(404)`), or they hang. Do not add this listener next to a framework that handles all
upgrades itself, such as `@fastify/websocket`: use its routes.

### With Fastify

With [`@fastify/websocket`](https://github.com/fastify/fastify-websocket) the check goes into `preValidation`, which runs
before the upgrade is answered, and `media` is the registry from above:

```ts
import websocket from '@fastify/websocket';
import { verifyRequest } from '@magick-comms/gossip-sdk';

await app.register(websocket); // once per server, before the routes
app.get(
  '/media',
  {
    websocket: true,
    preValidation: async (req, reply) => {
      const url = `wss://bot.example.com${req.raw.url}`; // as you gave it to GosSIP
      const check = await verifyRequest({ method: 'GET', url, headers: req.headers, consumer, secrets, nonceStore });
      if (!check.ok) return reply.code(check.httpStatus).send();
      if (media.isClosed) return reply.code(503).send();
    },
  },
  (socket) => {
    media.accept(socket); // in the same tick: no await before it
  },
);
```

An error in `preValidation` is answered with 500, which the edge treats like any refusal. Register the route outside the
scope of your own authentication hooks: the edge sends a signature, not your tokens.

### What to know about the upgrade

For `verifyRequest` see `api/signing.md` sections 5 and 6. Points that matter for this module:

- Without the check anyone who can reach the URL can speak and listen as a call. The registry trusts
  the `call_id` in `start` **because** the connection was verified.
- `X-Gossip-Call-Id` is not signed. Use it for logging at most.
- GosSIP waits 3 s for the upgrade. A slow check at answer costs the call.

**Refuse, do not accept and close.** The edge treats the two very differently once a call is up:

| You | The edge |
|---|---|
| refuse the upgrade (any answer but 101) | tries again at 0.25 s, 0.75 s, 1.75 s and then every 2 s, for its whole reconnect window |
| accept it and close the socket | counts it as one of the call's 5 reconnects and connects again at once. All 5 can be gone within 20 ms, and the call with them |

Only the **first** socket of a call is different: if that upgrade is refused, the call ends at once
(`stream_unavailable`). So take a replica out of the load balancer before you make it refuse.

If your `stream_url` holds something that tells you the call id, you can also refuse a call that is over:
`if (media.hasEnded(callId)) return refuse(410);`. It is true only after `stop` or the callback, never for a
call that was only lost here.

## Handle calls

```ts
media.on('call', (call) => {
  // Add listeners before you return. call.start has call_id, stream_params, from, to, ...
  call.on('audio', ({ audio }) => recogniser.write(audio)); // 160 bytes of A-law, every 20 ms
  call.on('dtmf', ({ digit }) => menu.press(digit));
  call.on('mark', ({ name, cleared }) => prompts.finished(name, cleared));
  call.on('interrupted', () => bot.pause());
  call.on('resumed', () => bot.repeatLastPrompt());
  call.on('ended', () => bot.dispose()); // frees what this process holds; for billing see below
});

media.on('orphan', ({ callId, endedBy }) => logger.warn({ call_id: callId, ended_by: endedBy }, 'late media socket'));

// In your callback handler, for `hangup` and `inbound-status` (examples/voice-service.ts has all of it):
media.hangup(event.call_id, event.reason);
```

A listener that throws, or returns a promise that rejects, does not disturb the socket or the other
listeners. It is reported as an `error` event with code `listener_error`. No event needs a listener,
`error` included.

## Send

| Method | What it does |
|---|---|
| `sendAudio(audio)` | Sends A-law audio, 1 to 16000 bytes (2 s) at a time. More is `too_large`. |
| `sendMark(name)` | A checkpoint. One `mark` event follows for every mark that was `sent`. |
| `clear()` | Drops everything not played yet (barge-in). |
| `playClip(clip)` | Plays a prepared clip at the right pace. |

They never throw. The first three return `sent`, or why nothing was sent: `not_started`, `closed`, `empty`,
`invalid`, `too_large` or `backpressure`. Audio that was not sent is not kept.

**Two limits on audio.** The edge plays in real time and keeps at most **2 s** of unplayed audio per
call; beyond that it drops the *oldest*. `sendAudio` does not pace, so if you produce speech
faster than real time, **send more only while `call.queuedMs` is below 1500**. Do not go closer to 2000:
`queuedMs` is reckoned from what you sent and when, and it cannot see the network. Audio that arrives 150 ms late
leaves 150 ms more in the edge's queue than it says, and what does not fit is lost without an error here. If you
send more than 2 s ahead by our own reckoning, an `error` event with code `playout_overflow` says so.

Separately, when more than `maxBufferedBytes` (64 KiB, about 6 s) waits in your own socket because the network is
slow, `sendAudio` returns `backpressure`.

**Mark names** should be used once per call. Names starting with `gossip-sdk:clip:` are refused.

**There is no hang-up here.** Closing the socket, with any code, only makes the edge connect again. End
a call with `gossip.calls.hangup(call.callId)` of the `GossipClient`.

### Clips

```ts
const playback = call.playClip(alaw); // 8000 Hz, mono, no WAV header
const { outcome, playedMs } = await playback.done; // never rejects
```

`outcome` is `played`, `cleared` (you called `clear()`), `cancelled` (`playback.cancel()`, which also
clears), `ended` (the socket dropped or the call ended) or `busy` (one clip at a time). `playedMs` is what the edge
has confirmed, so after an interruption you can go on with `alaw.subarray(playedMs * 8)`; up to about half a second is
heard twice.

Clips are sent 1 s ahead of play-out by default (`leadMs`). At most 1.8 s of audio is ever unconfirmed, what you sent
before the clip included, so even a network stall followed by a burst cannot overflow the edge. This holds as long as
you do not send more than a little audio of your own **while** the clip is playing. Right after live audio
without marks, a clip may wait a moment until the edge has confirmed that audio.

`cancel()` reports `cancelled` at once. If the socket is too full for the clear, it is sent as soon as there is
room; until then the caller still hears the clip and everything else you send is refused with `backpressure`.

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

`ended` means that the call has ended **in this process**. It fires on the call and on the registry, from whichever
comes first:

| `cause` | Meaning | Is the call over? |
|---|---|---|
| `stop` | The edge said so on the socket. `reason` is its reason. | Yes |
| `hangup` | You reported the callback. This works before any socket has been seen; then the event comes on the registry only, with `call: null`. | Yes |
| `lost` | No new socket came to this process in time. | **Not known.** It may be on another replica. |
| `shutdown` | You called `media.close()`. | Normally not |

**Never bill, release a number or slot, or hang up the call because of `lost` or `shutdown`.** Free what this process
holds, and wait for the `hangup` (or `inbound-status`) callback, or ask `gossip.calls.get(callId)`.

With several replicas, a call can go from A to B and later back to A. By then A has ended it as `lost`. It
then arrives at A as a new `call` event, with `start.resumed: true`, and has an `ended` of its own. So `ended` fires
once per `call_id` and process, unless a lost call comes back. After `stop` or `hangup` a call does not come
back: a socket for it is closed and reported as `orphan`. That is normally a socket that was only late. If it goes on, ask
`gossip.calls.get(callId)` before you hang up.

An ended call is remembered for 15 minutes (`rememberEndedMs`), longer than the edge repeats a callback. One callback can
come much later: if the edge crashed, it sends `hangup` with `edge_restart` when it is started again, perhaps
much later. `media.hangup()` then gives a second `ended`, with `call: null`. **So make what you do at the end of a call
idempotent by `call_id`**, as for every callback.

A call whose first `start` here has `resumed: true` comes from another replica, or from before a restart. It arrives
as a normal `call` event. Take it over, or end it with `gossip.calls.hangup(callId)`.

**Deploys.** In this order:

1. Take the replica out of the load balancer, so that no new call has its first socket here.
2. Call `media.close()`. It closes the sockets with 1001, and the edge connects the calls again at once.
3. Go on answering 503 to upgrades (`media.isClosed`, as in the sample) until the process exits. The edge
   tries those again until its window ends, 10 s by default; by then another replica must be reachable.

Each deploy uses up at least one of a call's 5 reconnects.

## Logging

The module logs call ids, stream ids, codes and reasons. It never logs audio, message content, stream URLs,
stream parameters, tokens or phone numbers. The `cause` of an `error` event is the original exception, so
look before you log it.

## Tests

`npm test` covers the module with a fake socket and runs the set-up code above. `npm run test:e2e` runs it
against the real edge and the simulated trunk (needs Go); there the signature of the upgrade is checked as well.
