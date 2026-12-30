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
