# GosSIP Node.js SDK

Client library for the [GosSIP](https://github.com/sapieonic/GosSIP/blob/main/README.md) edge: the control API, signed callbacks, live audio, and a
sync that keeps your trunks and numbers on the edge, whichever side restarts.

Node.js 20 or newer (CI tests 24), ES modules and CommonJS, no runtime dependencies. It knows the protocol and nothing
else: your tenants, your database and your web framework stay yours. MIT licence. The reasons for its design are in
[ADR 0045](https://github.com/sapieonic/GosSIP/blob/main/docs/adr/0045-node-sdk.md).

| | |
|---|---|
| `GossipClient` | Typed control API: calls, trunks, numbers, health |
| `TrunkSync` | Keeps the edge equal to your database |
| `verifyRequest`, `parseCallback`, `handleOnce` | Signed callbacks, each handled once |
| `answerInboundOffer`, `streamAnswer`, `rejectAnswer` | Inbound calls, inside the edge's time limit |
| `MediaCallRegistry` | Live audio across reconnects: [docs/media.md](docs/media.md) |
| `@magick-comms/gossip-sdk/testing` | `FakeEdge`, `FakeMedia` and `signRequest` for your own tests |

### Releasing

Raise the version in a pull request, and merge it:

```sh
npm version minor --no-git-tag-version      # package.json and package-lock.json
```

Raise `SDK_VERSION` in `src/` with it; a test compares the two. CI on `main` publishes a version that npm does not have, after the
tests of the SDK and its end-to-end run have passed. Any other merge publishes nothing. If the job fails, choose "Re-run all jobs". A version on npm
cannot be replaced: release the next one.

There is no npm token. npm trusts the job `sdk-publish` in `.github/workflows/ci.yml` of this repository, in the environment `npm`. If you
rename one of them, change npm too (`npm trust list`, `npm trust revoke`, then step 3). **One-time setup**, by an owner of the npm
scope with two-factor sign-in:

1. In GitHub, Settings › Environments, create `npm`, and under "Deployment branches and tags" admit only `main`. Set no required
   reviewers: a run that waits for one holds up the later runs on `main`, and with them the releases of the edge.
2. npm can trust a workflow only for a package that exists. Staging a version creates it, with a public placeholder `0.0.0-stage`. Stage
   an empty `0.0.1`, which CI will never publish, from an empty directory:

   ```sh
   mkdir gossip-sdk-name && cd gossip-sdk-name
   echo '{ "name": "@magick-comms/gossip-sdk", "version": "0.0.1" }' > package.json
   npx npm@latest login
   npx npm@latest stage publish --access public
   ```

   Do not approve it, and **do not reject it before step 4 is done**: rejecting the only staged version deletes the package again.
3. Let npm trust the job, here or in the settings of the package on npmjs.com (Trusted Publisher, GitHub Actions):

   ```sh
   npx npm@latest trust github @magick-comms/gossip-sdk --repo sapieonic/GosSIP --file ci.yml --env npm --allow-publish
   ```

4. Within two days, run the `ci` workflow on `main` by hand (Actions › ci › Run workflow). After that the unused trust expires: remove
   it with `npm trust revoke`, and repeat step 3.
5. When the version is on npm, reject the staged `0.0.1`. Then open the package's settings there and choose "Require two-factor authentication and disallow tokens".
   The trusted job keeps working.

The protocol itself is explained in the [consumer guide](https://github.com/sapieonic/GosSIP/blob/main/docs/consumer-guide.md).

## Install

```sh
npm install @magick-comms/gossip-sdk
```

For a version that is not on npm yet, pack a checkout and keep the tarball in
your repository:

```sh
cd sdk/node && npm ci && npm run build && npm pack      # writes magick-comms-gossip-sdk-0.1.0.tgz
cp magick-comms-gossip-sdk-0.1.0.tgz <your service>/vendor/
cd <your service> && npm install ./vendor/magick-comms-gossip-sdk-0.1.0.tgz
```

`npm ci` in a Docker build needs the tarball, so copy it before:

```dockerfile
COPY package.json package-lock.json ./
COPY vendor/ vendor/
RUN npm ci --omit=dev
```

Your lock file holds the checksum of the tarball. After you pack a changed one, run `npm install ./vendor/…` again.

**Upgrade the edge first**, then your service. The SDK works with an older edge, but not as well: see
[Limits](#limits) for one without `edge-started` and [Dialling](#dialling) for one without `X-Gossip-Expected-Boot-Id`.

## Quick start

```ts
import { GossipClient, TrunkSync } from '@magick-comms/gossip-sdk';

const gossip = new GossipClient({
  baseUrl: 'http://gossip.internal.example:8080',
  token: process.env['GOSSIP_TOKEN'] ?? '',
});

// Keeps the edge's trunks and numbers equal to what this function returns.
const sync = new TrunkSync({
  client: gossip,
  consumer: 'voice-core', // your consumer id at the edge
  source: async () => ({
    trunks: [
      {
        id: 'main',
        config: {
          host: 'sip.example.com',
          transport: 'udp',
          auth: { mode: 'digest', username: 'user', password: process.env['TRUNK_PASSWORD'] ?? '' },
          number_format: 'e164_plus',
          caller_id_header: 'from',
          max_channels: 10,
          cps: 2,
        },
      },
    ],
    dids: [{ number: '+918055500001', config: { trunk_id: 'main' } }],
  }),
});
sync.start();
await sync.requestSync();

const attempt = 'attempt-0001'; // your own id for this attempt to call
const { call } = await gossip.calls.create(
  {
    to: '+918055500002',
    from: '+918055500001',
    trunk_id: 'main',
    stream_url: 'wss://voice.example.com/media',
    client_ref: attempt,
  },
  { idempotencyKey: attempt },
);
console.log(call.id, call.state);
```

The edge forgets everything when it restarts. `TrunkSync` finds out and pushes again:

- **at once** when the edge's `edge-started` callback arrives. For that, pass your callbacks to
  `sync.handleCallback(event)`, as in the service below.
- when any answer to the same `GossipClient` shows a new boot id, or a dial finds that a trunk is missing;
- at the latest with a safety check, every 5 minutes by default. The check only reads if nothing changed.

You call `sync.requestSync()` after an edit. There is no polling loop to write.

## Try it locally

The repository has a simulated trunk, so you can place a call without a carrier. You need Go and Linux
(the trunk uses 127.0.0.2, which other systems do not have by default). In the root of the repository:

```sh
go build -o bin/ ./cmd/gossip ./test/simtrunk/cmd/gossip-simtrunk
./bin/gossip-simtrunk &    # a "carrier" on 127.0.0.2:5070; it echoes the audio of +919990000001

export GOSSIP_EXTERNAL_IP=127.0.0.1 GOSSIP_BIND_IP=127.0.0.1
export GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP=true GOSSIP_ALLOW_PRIVATE_TRUNK_HOSTS=true
export GOSSIP_ALLOW_LOOPBACK_CONSUMER_HOSTS=true GOSSIP_ALLOW_INSECURE_URLS=true
export GOSSIP_CONTROL_ADDR=127.0.0.1:8080 GOSSIP_OPS_ADDR=127.0.0.1:9090 GOSSIP_SPOOL_DIR=$(mktemp -d)
export GOSSIP_ADMIN_TOKEN=local-admin-token-0123456789abcdefghij
export GOSSIP_CONSUMERS=local
export GOSSIP_CONSUMER_LOCAL_TOKENS=local-control-token-0123456789abcdefgh
export GOSSIP_CONSUMER_LOCAL_CALLBACK_SECRETS=local-callback-secret-0123456789abcdef
export GOSSIP_CONSUMER_LOCAL_CALLBACK_URL=http://127.0.0.1:3000/events
export GOSSIP_CONSUMER_LOCAL_ALLOWED_URL_PREFIXES=http://127.0.0.1:3000/,ws://127.0.0.1:3000/
./bin/gossip
```

**The four `ALLOW` settings are for your own machine only.** They switch off what keeps the edge from being used to reach
private addresses, and allow unencrypted audio. In a second terminal, [`examples/local.mjs`](examples/local.mjs) syncs the trunk, dials, echoes the
audio and hangs up:

```sh
cd sdk/node && npm ci && npm run build && node examples/local.mjs
```

```text
sync: complete 1 pushed
call: call_01…
callback: ringing
callback: answer
media: 100 frames of 20 ms
callback: hangup completed, talked for 3 s
```

Stop the edge with Ctrl-C and start it again, and run the script once more: nothing needs to be set up again. For tests without
any of these processes see [Testing your service](#testing-your-service).

## A complete voice service

It syncs, verifies and answers callbacks and offers, accepts media sockets and dials. This is
[`examples/voice-service.ts`](examples/voice-service.ts); the tests run it against `FakeEdge` and against the real edge.
Needs `ws`.

```ts
import { createServer, type IncomingMessage, type ServerResponse } from 'node:http';
import type { Duplex } from 'node:stream';
import { WebSocketServer } from 'ws';
import {
  answerInboundOffer,
  type CreateCallResult,
  type EventStore,
  GossipClient,
  type GossipCallback,
  handleOnce,
  type InboundOfferAnswer,
  type InboundOfferCallback,
  type Logger,
  MEDIA_SUBPROTOCOL,
  MediaCallRegistry,
  type NonceStore,
  parseCallback,
  TrunkSync,
  type TrunkSource,
  verifyRequest,
} from '@magick-comms/gossip-sdk';

export interface VoiceServiceOptions {
  /** Private address of the edge's control API. */
  edgeUrl: string;
  token: string;
  consumer: string;
  /** One callback secret, or two while rotating. */
  secrets: string[];
  /** Where the edge reaches this service, exactly as configured there, without a slash at the end. */
  publicUrl: string;
  /** Shared by all replicas: `new RedisNonceStore(redis)` and `new RedisEventStore(redis)`. */
  nonces: NonceStore;
  events: EventStore;
  /** Reads trunks and numbers from your database. */
  loadTrunks: TrunkSource;
  /** Your business logic. A callback that rejects here is delivered again. */
  onEvent: (event: GossipCallback) => Promise<void>;
  onOffer: (offer: InboundOfferCallback, signal: AbortSignal) => Promise<InboundOfferAnswer>;
  /** The edge restarted. Its live calls are over: close the ones you stored with the old boot id. */
  onEdgeRestart: (oldBootId: string) => void;
  logger: Logger;
}

export function createVoiceService(options: VoiceServiceOptions) {
  const { consumer, secrets, publicUrl, nonces, logger } = options;
  const streamUrl = `${publicUrl.replace(/^http/, 'ws')}/media`;

  const gossip = new GossipClient({ baseUrl: options.edgeUrl, token: options.token, logger });
  const sync = new TrunkSync({
    client: gossip,
    consumer,
    source: options.loadTrunks,
    logger,
    onBootChange: (oldBootId) => options.onEdgeRestart(oldBootId),
  });
  const media = new MediaCallRegistry({
    logger,
    reconnectWindowMs: 10_000, // the operator's GOSSIP_STREAM_RECONNECT_WINDOW
  });

  // --- Callbacks and offers ---

  /**
   * The edge sends an offer a second time, at once, when the connection broke before the answer. Both
   * get the same answer, so `onOffer` runs once for a call. The second one can reach another replica:
   * if `onOffer` writes something that must happen once, key it by `call_id` in your database.
   */
  const offers = new Map<string, ReturnType<typeof answerInboundOffer>>();
  function answerOnce(offer: InboundOfferCallback, receivedAtMs: number): ReturnType<typeof answerInboundOffer> {
    const known = offers.get(offer.event_id);
    if (known) return known;
    const answer = answerInboundOffer(offer, options.onOffer, { receivedAtMs });
    offers.set(offer.event_id, answer);
    setTimeout(() => offers.delete(offer.event_id), 60_000).unref();
    return answer;
  }

  async function receive(req: IncomingMessage, res: ServerResponse): Promise<void> {
    const receivedAtMs = performance.now();
    if (req.method !== 'POST' || (req.url !== '/events' && req.url !== '/offers')) {
      res.writeHead(404).end();
      return;
    }
    const rawBody = await readBody(req);
    // 401 for a forged request, 503 when the nonce store is down: then the edge tries again.
    const verified = await verifyRequest({
      method: 'POST',
      url: publicUrl + req.url,
      headers: req.headers,
      rawBody,
      consumer,
      secrets,
      nonceStore: nonces,
    });
    if (!verified.ok) {
      logger.warn({ reason: verified.reason }, 'callback refused');
      res.writeHead(verified.httpStatus).end();
      return;
    }
    const event = parseCallback(rawBody);
    if (event.event === 'inbound-offer') {
      const { status, body } = await answerOnce(event, receivedAtMs);
      res.writeHead(status, { 'content-type': 'application/json' }).end(body && JSON.stringify(body));
      return;
    }
    if (event.event === 'edge-started') {
      // It only starts a sync. A replica that is not syncing says 503, and the edge tries again.
      res.writeHead(sync.handleCallback(event) ? 204 : 503).end();
      return;
    }
    if (event.event === 'unknown') {
      res.writeHead(204).end(); // from a newer edge: still a 2xx, or it counts as an error there
      return;
    }
    if (event.event === 'hangup' || event.event === 'inbound-status') media.hangup(event.call_id, event.reason);
    const outcome = await handleOnce(event.event_id, () => options.onEvent(event), { store: options.events });
    res.writeHead(outcome === 'busy' ? 503 : 204).end();
  }

  const server = createServer((req, res) => {
    receive(req, res).catch((error: unknown) => {
      // Your handler failed, or a store did. Anything but 2xx or 4xx is delivered again.
      logger.error({ error: error instanceof Error ? error.name : 'unknown' }, 'callback failed');
      if (!res.headersSent) res.writeHead(503);
      res.end();
    });
  });

  // --- Media ---

  const sockets = new WebSocketServer({
    noServer: true,
    maxPayload: 256 * 1024,
    handleProtocols: (offered) => (offered.has(MEDIA_SUBPROTOCOL) ? MEDIA_SUBPROTOCOL : false),
  });

  async function upgrade(req: IncomingMessage, socket: Duplex, head: Buffer): Promise<void> {
    // The URL is the one you dialled with, and an upgrade has no body.
    const verified = await verifyRequest({
      method: 'GET',
      url: streamUrl + (req.url ?? '').slice('/media'.length),
      headers: req.headers,
      consumer,
      secrets,
      nonceStore: nonces,
    });
    if (!verified.ok) {
      logger.warn({ reason: verified.reason }, 'media socket refused');
      refuse(socket, verified.httpStatus);
      return;
    }
    if (media.isClosed) {
      refuse(socket, 503); // the edge tries again and finds another replica
      return;
    }
    if (socket.destroyed) return;
    sockets.handleUpgrade(req, socket, head, (ws) => media.accept(ws));
  }

  server.on('upgrade', (req: IncomingMessage, socket: Duplex, head: Buffer) => {
    socket.on('error', () => socket.destroy()); // a reset during the check must not end the process
    if (!/^\/media(\?|$)/.test(req.url ?? '')) {
      refuse(socket, 404);
      return;
    }
    upgrade(req, socket, head).catch(() => refuse(socket, 503));
  });

  return {
    gossip,
    sync,
    media,
    server,

    /** Call it when the HTTP server listens, so that no `edge-started` is missed. */
    start: () => sync.start(),

    /** After every committed change of a trunk or a number. */
    trunksChanged: () => sync.requestSync(),

    /** `attemptId` names this attempt to call; a new attempt needs a new one. */
    dial: (attemptId: string, to: string, from: string, trunkId: string): Promise<CreateCallResult> =>
      gossip.calls.create(
        { to, from, trunk_id: trunkId, stream_url: streamUrl, client_ref: attemptId },
        { idempotencyKey: attemptId },
      ),

    /** For a deploy. Live calls go on: the edge connects their audio again, to a replica that still runs. */
    async stop(): Promise<void> {
      const closed = new Promise((resolve) => server.close(resolve)); // no new connections from here on
      media.close();
      server.closeIdleConnections();
      await sync.stop(); // an `edge-started` on an open connection now gets 503
      await closed;
    },
  };
}

async function readBody(req: IncomingMessage): Promise<Buffer> {
  const chunks: Buffer[] = [];
  let size = 0;
  for await (const chunk of req as AsyncIterable<Buffer>) {
    size += chunk.length;
    if (size > 256 * 1024) throw new Error('body too large');
    chunks.push(chunk);
  }
  return Buffer.concat(chunks);
}

function refuse(socket: Duplex, status: number): void {
  if (!socket.destroyed) socket.end(`HTTP/1.1 ${status} Refused\r\nConnection: close\r\nContent-Length: 0\r\n\r\n`);
}
```

**With Fastify**, take [`examples/fastify.ts`](examples/fastify.ts) for the callbacks and offers, and the route in
[docs/media.md](docs/media.md#with-fastify) for the media socket. Both are tested, on one server. The signature covers the raw
body, so the callbacks are in a plugin of their own with a parser that leaves the body alone, and `verifyRequest` runs in
`preValidation`. Register all of these routes outside the scope of your own authentication hooks: the edge sends a signature, not your
tokens, and it does not repeat a callback that gets a 401. On shutdown call `media.close()` before `app.close()`, and `sync.stop()` last.

What to keep when you adapt them:

- **Verify the raw bytes**, before any JSON parser has touched the body. `url` is the address as configured at the
  edge, whatever a proxy has made of it.
- **Catch everything** in an async handler, and answer 503. `verifyRequest` itself answers a failing nonce store with
  `httpStatus: 503`; your own code and the event store can throw. An unhandled rejection ends the process, and a 4xx
  makes the edge give up on the callback.
- **Use shared stores** when you have more than one replica. `RedisNonceStore` and `RedisEventStore` take an `ioredis`
  client; see [Redis](#redis) for how to set it up. The memory stores are for one process and for tests.
- **Take the time when a request arrives** and give it to `answerInboundOffer` as `receivedAtMs`. The edge waits 4 s for an offer, the time
  for the body and the nonce store included.
- **Expect an `inbound-status` before its offer, or without one.** A caller can hang up while the offer is on its way. Store the
  status under its `call_id` even when you have never seen that call, and in `onOffer` answer `rejectAnswer` for a call whose status
  you already have. Otherwise you keep a call open that no callback will close.
- **Answer 503 to an `edge-started` that `sync.handleCallback` returns `false` for.** This replica is not syncing (not started yet, or
  stopping), so the edge delivers it again, to another one.
- **Answer 2xx to events you do not know** (`event.event === 'unknown'`). New ones may be added.
- **Refuse media sockets once the registry is closed** (`media.isClosed`), as above: the edge then tries again and finds
  another replica. Accepting and closing them uses up a call's reconnects within milliseconds. `media.hasEnded(callId)` tells
  whether a call is really over; an `ended` event with cause `lost` only means that this process no longer has it.
- **On a server that has other WebSocket paths, leave those alone.** The example owns its server and answers 404 to every foreign
  upgrade. Node.js calls all `upgrade` listeners for each request, so on a shared server yours must return without touching the
  socket when the path is not its own; otherwise it breaks the sockets of the others.
- **Pace your audio.** `sendAudio` returns `queue_full` and sends nothing when the edge's 2 s of unplayed audio are full. Speech synthesis is
  faster than real time, so use the loop in [docs/media.md](docs/media.md#send), and `playClip` for prepared audio.
- **Start the sync when the server listens.** It does not matter whether the edge is up yet.

## What happens when…

| | |
|---|---|
| the edge restarts or crashes | It announces itself with `edge-started`; the sync asks `GET /v1/health`, sees the new boot id and pushes everything. `onBootChange` tells you that all calls of the old boot id are over. |
| `edge-started` is lost, late, repeated or replayed | It is only a hint. A lost one is made up for by the next call or the safety check; the others change nothing. |
| the edge restarts again during a sync | The run stops writing and starts over with the new process. |
| your service restarts | `start()` compares and pushes every trunk once. The edge ignores what is the same, so live calls and registrations go on. |
| your service starts before the edge | The sync tries again after 1 s, 2 s, 4 s … 30 s at most. Each wait is 50 to 100 % of that at random, so that replicas spread out. |
| several replicas start together | All push the same data, which is harmless: the edge ignores a PUT that changes nothing. |
| the private path is down | The same back-off. When it is back and the edge did not restart, nothing is pushed again needlessly. |
| you edit a trunk while a sync runs | One more run follows, however many edits there were. |
| you change a password | It is pushed. The edge never shows passwords, so `TrunkSync` keeps a keyed digest of what it pushed, in memory. |
| you disable or delete a trunk | Leave it out of the source. Its numbers are deleted first, then the trunk. Live calls on it go on. |
| one trunk is invalid, or its host does not resolve | The others are pushed. See `onResult` and `status().problems`. A refused item is tried again when it changes, the edge restarts, or at a safety check. |
| another consumer owns a number | That number is `rejected` with `did_owned_by_other_consumer`; the rest goes on. |
| your source throws or hangs | Nothing on the edge changes. It is asked again with back-off. |
| your source returns no trunks, or no numbers, although the edge has some | None of that kind are deleted, `onError` gets phase `empty_source`. See [Limits](#limits) for how to remove the last one. |
| your source returns an entry that cannot be used: a number without its `+`, no `config`, `trunk_id: undefined`, a `BigInt` | Its item stays on the edge as it is. An entry without a usable id could be any item: a number like that keeps all numbers of the trunks you still have, a trunk like that keeps all trunks and numbers. A trunk that is no longer in a readable list goes all the same, with its numbers, unless one of them is moving to a trunk that is not on the edge yet: then both stay until that trunk is accepted. `onError` gets phase `invalid_source`, the state is `degraded`, and everything else is pushed. |
| the token is wrong | An error in the log, `onError` with phase `auth`, and a try every 60 s. |
| the token is that of another deployment | `GET /v1/health` names another consumer than your `consumer`. Nothing else is asked, written or deleted, and `onError` gets phase `consumer`. |
| somebody else changes or deletes what the sync pushed | It is pushed again at the next check, with a line in the log. When the same item is found changed at four checks in a row, the state is `degraded` and `onError` gets phase `conflict`: two databases probably share one consumer. That usually takes a quarter to half an hour, seldom more than one. An edit that another replica has pushed and taken back looks the same once, so a single find is no alarm. |
| the edge answers 429 or 5xx | The sync waits at least as long as the edge asks. |
| a dial gets no answer | `error.outcome` is `unknown`: the phone may be ringing. See below. |
| a dial finds its trunk missing (404) | The dial fails, and a sync starts, at most one per 10 s. |
| a call is up when the edge crashes | You get its `hangup` with reason `edge_restart` once the edge is back, before or after `edge-started`. |
| a callback is delivered twice | `handleOnce` runs your handler once. If the handler failed, the next delivery runs it again. |
| Redis is down or hangs | After 1.5 s at most (`storeTimeoutMs`), callbacks, offers and media upgrades get 503. Callbacks come again for 10 minutes; offers and the first media socket of a call do not, so those calls fail. |

## Redis

The SDK waits 1.5 s for each answer of a store and then says 503 (`storeTimeoutMs` of `verifyRequest` and `handleOnce`). The client must do
its part, or it is of no use after the first trouble:

```js
new Redis(url, {
  maxRetriesPerRequest: 1, // fail fast; the default of 20 keeps a command for many seconds
  commandTimeout: 1_000, // a Redis that is frozen or fails over answers nothing and closes nothing
  retryStrategy: (attempt) => Math.min(attempt * 200, 2_000), // for ever
});
```

- **`retryStrategy` must never return `null`.** A client that has given up stays closed when Redis is back, and every callback gets 503
  until the process restarts. If the client your service already has does that, give the stores one of their own.
- **Not the client of a job queue** with `maxRetriesPerRequest: null`: its commands wait without end while Redis is away and then arrive all
  at once.
- The nonce store needs a Redis that does not evict keys under memory pressure (`noeviction`, or room to spare).

## Dialling

`calls.create` places one call or none. When the answer gets lost it asks the same edge process what became of the
dial, for up to 15 s (`recoverMs`). If it cannot find out, or the edge says no, it throws a `GossipError` with an `outcome`:

| `outcome` | Meaning | What to do |
|---|---|---|
| `refused` | The edge itself answered and there is no call. | No callback will come: close the attempt. See `code`; `retryable` and `retryAfterMs` say whether later may help. A later attempt needs a new `idempotencyKey` when `newKeyRequired` is set (`auth_rejected`, `refused`, `rate_limited`, `not_sent`): the old one gets the same answer again for 24 hours. For the others, such as `500 internal_error` with `invite_not_sent`, either will do. |
| `not_sent` | The request did not reach the edge. | Dial again. |
| `unknown` | Nobody knows. The phone may be ringing. | Keep the call open. You may ask again as below; do not dial with a new key until you know. |

**To ask again**, also from another process or after a restart of yours, keep `error.bootIdBeforeDial` with the attempt
and call `create` with the same request, the **same** `idempotencyKey`, and that value as `expectedBootId`. The SDK
then reads the edge's boot id afresh:

- It is the same: the dial is repeated, and the edge answers with the call it placed for that key within the last 24 hours. If
  the first request never arrived, this places the call now. The result is the call, or a refusal that is about the call.
- It is another one: nothing is dialled, and you get a `GossipRepeatError` with code `boot_changed`. The call, if there was one, ended
  with the old process. Whether the phone rang before that stays unknown, so the `outcome` does, too: calling again is your
  decision, and needs a new key.
- There is no usable answer: `GossipRepeatError` with code `unanswered`. The call is as unknown as before.

`bootIdBeforeDial` is missing when asking again could place a second call or cannot tell anything, as the table shows, and
when the client had not had any answer from the edge before the dial. (Ask `gossip.health()` once at start, or
run `TrunkSync` on the same client.) Do not use `gossip.bootId` in its place: it is what the *last* answer
said, and does not change when the edge restarts but when the client hears of it.

These answers have the outcome `unknown`, too:

| Answer | Why | Asking again |
|---|---|---|
| `409 idempotency_conflict`, `in_progress` | Another request with this key is still dialling. | Yes, with `bootIdBeforeDial`. |
| `409 idempotency_conflict`, `body_mismatch` | The key was used for another request, and that call may be up. | No. You have used one key for two attempts. |
| `500 internal_error`, `invite_maybe_sent` | The edge failed after it may have dialled. `error.callId` is the call, if it got that far; then the edge ends it and sends its `hangup`. Without a `callId` there may be no callback at all. | Safe, but you get the same answer. |
| `500 internal_error` with no reason | The edge cannot tell whether it had dialled, or is an older one, which never says. | No: it may have dropped the key. |
| any error without the edge's `X-Gossip-Boot-Id` header, for example a gateway's 504 | Something between you and the edge answered. A proxy in front of the edge must pass this header on. | Yes, with `bootIdBeforeDial`; `create` does it by itself. |

**To close an attempt that stays `unknown`.** Its `hangup` closes it, found by `client_ref`. But there may never be one: perhaps no call was
placed, or the edge failed or restarted before the call was answered. So let a job look at the attempts that are left:

- With an `error.callId`, `gossip.calls.get(callId)` tells how the call ended (`state: 'ended'`, `status`, `reason`), for 24 hours. Before
  that, a 404 means that the edge has restarted since, and the call is over.
- Without one, close it as "outcome unknown" when `ring_timeout_s` + `max_duration_s` + 35 minutes have passed since the dial: about 1 h 40 min
  with the defaults (45 s and 1 h), and 4 h 40 min with the longest values (3 min and 4 h). The edge ends every call at these two limits,
  needs up to a minute for that, and then tries each of the at most three callbacks (`ringing`, `answer`, `hangup`) for 10 minutes. After
  that no call of this dial is up, and a callback can still come only from an edge that was down in the meantime: it reports the calls a crash
  cut off once it is back. So keep `client_ref` findable, and let a late `hangup` correct the attempt.
- Do not ask again that late: if the first request never arrived, that places the call now.

**A restart in between.** Every repeat also carries the boot id in `X-Gossip-Expected-Boot-Id`, so an edge that restarts after
the check refuses it (`boot_changed`) instead of dialling a second time. An edge older than that header ignores it. With such
an edge a restart in the few milliseconds between the check and the repeat can ring the phone twice; if that must
not happen, set `recover: false` and never repeat, or upgrade the edge. The first request goes without the header: no process has dialled for
its key yet, so an edge that has just restarted may, and naming the old one would only get the dial refused.

**Save the attempt before you dial.** Callbacks travel on their own: `ringing`, and even `hangup`, can arrive before `create`
returns, so your service may not know the `call_id` yet. Write the attempt with its idempotency key first, pass the same id as
`client_ref`, and find the attempt by the callback's `client_ref`.

`error.callbacksWillFollow` says whether to keep the call open and wait for its `hangup`. In doubt it is `'unknown'`,
which is truthy.

## Trunk sync

`source` must read the **primary** database each time. A cached answer, or one from a read replica that lags behind, can undo a newer edit. `sync.status()` is made for a
readiness page or a metric: `state` is `synced`, `degraded` (some items have problems), `failing`, `starting` or `stopped`.
Do not fail your liveness probe on it: a restart of your service does not help the edge.

The hooks `onResult`, `onHealth`, `onBootChange` and `onError` may throw; the sync goes on. Results carry
full numbers, so use `maskNumber` before you log them. The SDK's own logs and errors never contain tokens, passwords,
stream URLs or full numbers. A run that changed something logs one line at `info`, and one for each deletion; every
other item is logged at `debug`.

## Limits

- **One database per consumer id.** `TrunkSync` deletes what its source does not have. Two services that share a
  consumer id, or staging with the consumer id and token of production, delete each other's trunks; `onError` tells you (phase `conflict`)
  but cannot decide who is right, and a service that calls `requestSync` every few minutes may repair everything before a check sees it. Ask the operator for a second consumer, or set `deleteUnknown: false`.
- **How long a full push takes.** One request per trunk and number, 16 at a time (`concurrency`): 10,000 numbers take
  about 25 s when an answer takes 40 ms. The edge accepts 256 connections from one address by default
  (`GOSSIP_HTTP_MAX_CONNS_PER_IP`) and closes the others, so keep replicas × `concurrency` plus your dials well below that when
  your replicas share an address.
- **An empty list is not believed, a short one is.** With no trunks at all, or no numbers at all, nothing of that kind is
  deleted. So the last one stays until you remove it on purpose: take it out of your database, then call
  `gossip.dids.delete(number)`, and for a trunk `gossip.trunks.delete(id)` once its numbers are gone. Or set `allowEmpty: true`
  and throw in your source whenever you are not sure. Numbers still go together with their trunk. A source that returns *some* of
  the items is taken literally.
- **Two versions of your service at once.** During a rolling deploy, old and new code may turn the same row into different trunks,
  for example because the new one sets another field. Then each pushes its own at each of its checks and starts, and every
  push replaces the trunk and registers it again, until the old version is gone. Keep such deploys short, or change the
  mapping in a release of its own.
- **An edge without `edge-started`** (before [ADR 0044](https://github.com/sapieonic/GosSIP/blob/main/docs/adr/0044-edge-started-callback.md)): set
  `checkIntervalMs: 5_000` until it is upgraded. Its `GET /v1/health` does not name the consumer either. With the wrong token
  nothing is written where that consumer has trunks, but on an empty edge the first few trunks are, before the answers tell.
- **Nothing warns you when `edge-started` never arrives**, for example because your callback route does not pass it to `sync.handleCallback`.
  The sync cannot tell: with several replicas only one of them gets it. Try it once in staging: restart the edge, and one
  replica must call `onBootChange` within seconds. If it takes minutes, only the safety check has found out.
- **Replicas do not take turns.** Each reads the source again after it wrote, so the last edit wins. One case the next check
  cannot see: a replica that was paused in the middle of a push writes an old password to a trunk whose host has changing DNS
  answers. Any later push of that trunk, or `requestSync({ force: true })`, repairs that.
- **Trunk hosts with rotating DNS.** The edge resolves the host on every push and treats another set or order of addresses
  as a change: the trunk is replaced and registers again. The sync therefore pushes only what changed, but
  a restart of your service pushes every trunk once.
- **`reconnectWindowMs` must match the operator's `GOSSIP_STREAM_RECONNECT_WINDOW`** (both 10 s by default). Too
  low, and calls end in your process that the edge brings back a moment later.
- **`MediaCallRegistry` lives in one process.** When a call's socket moves to another replica, that one sees a new call
  with `start.resumed: true`; this one reports it as `lost`. What the conversation needs to go on must be in a shared store.
- **50 trunks and 10,000 numbers per consumer** by default; the edge refuses more with `limit_reached`.

## Testing your service

```ts
import { GossipClient, TrunkSync, type TrunkSource } from '@magick-comms/gossip-sdk';
import { FakeEdge } from '@magick-comms/gossip-sdk/testing';

/** The edge restarts and its message is lost; the next call finds out. */
export async function survivesARestart(loadTrunks: TrunkSource): Promise<string[]> {
  const edge = new FakeEdge();
  const gossip = new GossipClient({ baseUrl: 'http://edge.example.com', token: edge.token, fetch: edge.fetch });
  const sync = new TrunkSync({ client: gossip, consumer: edge.consumer, source: loadTrunks });
  sync.start();
  await sync.requestSync();

  edge.restart(); // forgets everything, as the real one
  await gossip.health(); // any request shows the new boot id
  await sync.requestSync();
  await sync.stop();
  return edge.trunkIds;
}
```

`FakeEdge` keeps trunks, numbers and calls in memory like the edge, delivers signed callbacks to your server, and can
restart, go down, lose answers and fail on demand. The end-to-end tests send the same requests to it and to the real edge and compare the answers.
It has no SIP and no audio.

`FakeMedia` is the edge's end of one call's audio: it hands a socket to your `MediaCallRegistry`, speaks, presses keys, plays what
you send in real time, and can drop the connection. See [docs/media.md](docs/media.md#testing-your-media-code).

It refuses the requests the real edge refuses, with the same status, `field` and `problem`: the limits of the bodies come from the
contract, and random requests go to both in the SDK's own tests. To check your stream, callback and offer URLs, too, give it the
operator's `allowedUrlPrefixes` (and `allowInsecureUrls: false`); a `fallback_clip_id` must be in `clips`. It does not model: channel, rate and login limits, a
trunk that is down, the operator's own lists of destinations and numbers, recording, the size of a body, and the edge's own address as a
trunk's host. It accepts documentation addresses such as 203.0.113.10, which a real edge refuses.

## Working on the SDK

```sh
npm ci
npm run lint            # types
npm test
npm run generate        # after a change in api/: the types in src/generated
npm run generate:check
npm run build
npm run test:pack       # installs the packed tarball and loads it with import, require and TypeScript
npm run test:e2e        # against the real edge and the simulated trunk; needs Go
```

`make sdk-check` in the repository root runs all of it. The code blocks above are copies of the files in `examples/`; a test
compares them.
