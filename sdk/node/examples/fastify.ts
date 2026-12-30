import type { FastifyInstance, FastifyReply, FastifyRequest } from 'fastify';
import {
  answerInboundOffer,
  type EventStore,
  type GossipCallback,
  handleOnce,
  type InboundOfferAnswer,
  type InboundOfferCallback,
  type MediaCallRegistry,
  type NonceStore,
  parseCallback,
  type TrunkSync,
  verifyRequest,
} from '@magick-comms/gossip-sdk';

// The callbacks and offers of the edge. The media socket is a route of its own: see docs/media.md.
// Register both outside the scope of your own authentication hooks: the edge sends a signature, not
// your tokens, and it does not repeat a callback that gets a 401.

export interface GossipRoutesOptions {
  consumer: string;
  secrets: string[];
  /** Where the edge reaches this service, without a slash at the end. */
  publicUrl: string;
  nonces: NonceStore;
  events: EventStore;
  sync: TrunkSync;
  media: MediaCallRegistry;
  onEvent: (event: GossipCallback) => Promise<void>;
  onOffer: (offer: InboundOfferCallback, signal: AbortSignal) => Promise<InboundOfferAnswer>;
}

export async function addGossipRoutes(app: FastifyInstance, options: GossipRoutesOptions): Promise<void> {
  const { consumer, secrets, publicUrl, nonces, sync, media } = options;

  /** Answers 401, or 503 when the nonce store is down, and then no handler runs. */
  async function verify(request: FastifyRequest, reply: FastifyReply): Promise<unknown> {
    const verified = await verifyRequest({
      method: 'POST',
      url: publicUrl + request.url,
      headers: request.headers,
      rawBody: request.body as Buffer,
      consumer,
      secrets,
      nonceStore: nonces,
    });
    if (verified.ok) return undefined;
    request.log.warn({ reason: verified.reason }, 'request refused');
    return reply.code(verified.httpStatus).send();
  }

  // A plugin of its own: the raw body is only for these routes, the others keep Fastify's JSON parser.
  await app.register(async (routes) => {
    routes.removeContentTypeParser('application/json');
    routes.addContentTypeParser('application/json', { parseAs: 'buffer' }, (_request, body, done) => done(null, body));
    const arrivedAt = new WeakMap<FastifyRequest, number>();
    routes.addHook('onRequest', async (request) => void arrivedAt.set(request, performance.now()));
    routes.addHook('preValidation', verify); // the body has been read, and nothing has looked at it
    routes.setErrorHandler((error, request, reply) => {
      // Your handler or a store failed: anything but 2xx or 4xx is delivered again.
      request.log.error({ error: error instanceof Error ? error.name : 'unknown' }, 'callback failed');
      return reply.code(503).send();
    });

    routes.post('/events', async (request, reply) => {
      const event = parseCallback(request.body as Buffer);
      if (event.event === 'edge-started') return reply.code(sync.handleCallback(event) ? 204 : 503).send();
      if (event.event === 'unknown') return reply.code(204).send();
      if (event.event === 'hangup' || event.event === 'inbound-status') media.hangup(event.call_id, event.reason);
      const outcome = await handleOnce(event.event_id, () => options.onEvent(event), { store: options.events });
      return reply.code(outcome === 'busy' ? 503 : 204).send();
    });

    // The edge may send an offer twice: `answerOnce` of voice-service.ts gives both the same answer.
    routes.post('/offers', async (request, reply) => {
      const offer = parseCallback(request.body as Buffer);
      if (offer.event !== 'inbound-offer') return reply.code(400).send();
      const receivedAtMs = arrivedAt.get(request);
      const { status, body } = await answerInboundOffer(offer, options.onOffer, receivedAtMs === undefined ? {} : { receivedAtMs });
      return reply.code(status).send(body);
    });
  });
}
