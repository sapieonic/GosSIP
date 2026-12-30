import websocket from '@fastify/websocket';
import Fastify from 'fastify';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { WebSocket } from 'ws';
import { addGossipRoutes, type GossipRoutesOptions } from '../examples/fastify.js';
import { MEDIA_SUBPROTOCOL, MediaCallRegistry, MemoryEventStore, MemoryNonceStore, streamAnswer, TrunkSync, verifyRequest } from '../src/index.js';
import { FakeEdge, newId, signRequest } from '../src/testing/index.js';
import { runSample } from './media/support.js';
import { clientFor, fixture, freePort } from './support.js';

// The Fastify example over real sockets, on one server with the media route of docs/media.md.

/** What docs/media.md takes for the address of the service. */
const MEDIA_URL = 'wss://bot.example.com';

const closers: (() => Promise<unknown>)[] = [];
afterEach(async () => {
  for (const close of closers.splice(0)) await close();
});

async function setUp(overrides: Partial<GossipRoutesOptions> = {}) {
  const port = await freePort();
  const publicUrl = `http://127.0.0.1:${port}`;
  const edge = new FakeEdge({ callbackUrl: `${publicUrl}/events` });
  const sync = new TrunkSync({ client: clientFor(edge), consumer: edge.consumer, source: async () => ({ trunks: [] }) });
  const media = new MediaCallRegistry({});
  const onEvent = vi.fn(async () => {});
  const app = Fastify();
  const nonces = overrides.nonces ?? new MemoryNonceStore();
  await addGossipRoutes(app, {
    consumer: edge.consumer,
    secrets: edge.secrets,
    publicUrl,
    nonces,
    events: new MemoryEventStore(),
    sync,
    media,
    onEvent,
    onOffer: async () => streamAnswer({ stream_url: 'wss://voice.example.com/media' }),
    ...overrides,
  });
  await runSample(
    "import websocket from '@fastify/websocket'",
    { '@fastify/websocket': websocket, '@magick-comms/gossip-sdk': { verifyRequest } },
    { app, media, consumer: edge.consumer, secrets: edge.secrets, nonceStore: nonces },
  );
  app.post('/other', async (request) => ({ parsed: request.body }));
  await app.listen({ port, host: '127.0.0.1' });
  closers.push(async () => {
    media.close();
    await app.close();
    await sync.stop();
  });
  const signed = (path: string, method: 'POST' | 'GET', body?: unknown) =>
    signRequest({ method, url: (method === 'GET' ? MEDIA_URL : publicUrl) + path, body, consumer: edge.consumer, secrets: edge.secrets });
  const connect = (path: string, headers: Record<string, string>) => {
    const socket = new WebSocket(publicUrl.replace('http', 'ws') + path, MEDIA_SUBPROTOCOL, { headers });
    return new Promise<WebSocket | number>((resolve) => {
      socket.once('open', () => resolve(socket));
      socket.once('unexpected-response', (_req, res) => resolve(res.statusCode ?? 0));
      socket.on('error', () => {});
    });
  };
  return { edge, sync, media, onEvent, publicUrl, signed, connect };
}
const hangup = () => ({ ...fixture('callback-hangup-busy'), event_id: newId('evt') });

describe('the Fastify example', () => {
  it('handles an event once, and leaves the other routes their JSON parser', async () => {
    const { edge, onEvent, publicUrl } = await setUp();
    const event = hangup();
    expect(await edge.deliver(event)).toBe(204);
    expect(await edge.deliver(event, { attempt: 2 })).toBe(204);
    expect(onEvent).toHaveBeenCalledTimes(1);
    expect(await edge.deliver({ event: 'brand-new', event_id: newId('evt') })).toBe(204);
    const other = await fetch(`${publicUrl}/other`, { method: 'POST', headers: { 'content-type': 'application/json' }, body: '{"a":1}' });
    expect(await other.json()).toEqual({ parsed: { a: 1 } });
  });

  it('starts a sync for edge-started, and sends it back when it is not syncing', async () => {
    const { edge, sync } = await setUp();
    expect(await edge.sendEdgeStarted()).toBe(503);
    sync.start();
    expect(await edge.sendEdgeStarted()).toBe(204);
  });

  it('answers an offer', async () => {
    const { publicUrl, signed } = await setUp();
    const { headers, body } = signed('/offers', 'POST', fixture('callback-inbound-offer'));
    const response = await fetch(`${publicUrl}/offers`, { method: 'POST', headers, body });
    expect([response.status, await response.json()]).toEqual([200, { action: 'stream', stream_url: 'wss://voice.example.com/media' }]);
  });

  it('refuses what is not signed, replayed or changed', async () => {
    const { publicUrl, signed, connect, onEvent } = await setUp();
    const { headers, body } = signed('/events', 'POST', hangup());
    const post = async (text: string) => (await fetch(`${publicUrl}/events`, { method: 'POST', headers, body: text })).status;
    expect(await post(body.replace('486', '200'))).toBe(401);
    expect(await post(body)).toBe(204);
    expect(await post(body)).toBe(401);
    expect(onEvent).toHaveBeenCalledTimes(1);
    expect(await connect('/media', {})).toBe(401);
  });

  it('works next to the media route: hands a signed socket to the registry, once, and none after close', async () => {
    const { media, signed, connect } = await setUp();
    const { headers } = signed('/media?t=a%20b', 'GET');
    const socket = (await connect('/media?t=a%20b', headers)) as WebSocket;
    expect(socket.protocol).toBe(MEDIA_SUBPROTOCOL);
    const start = fixture('ws-start');
    socket.send(JSON.stringify(start));
    await vi.waitFor(() => expect(media.get(start['call_id'] as string)).toBeDefined());
    expect(await connect('/media?t=a%20b', headers)).toBe(401);
    media.close();
    expect(await connect('/media', signed('/media', 'GET').headers)).toBe(503);
  });

  it('answers 503 when a store or the handler fails', async () => {
    const down = () => Promise.reject(new Error('redis down'));
    const first = await setUp({ nonces: { add: down } });
    expect(await first.edge.deliver(hangup())).toBe(503);
    expect(await first.connect('/media', first.signed('/media', 'GET').headers)).toBe(503);
    const second = await setUp({ events: { claim: down, complete: down, release: down } });
    expect(await second.edge.deliver(hangup())).toBe(503);
    const third = await setUp({ onEvent: down });
    expect(await third.edge.deliver(hangup())).toBe(503);
  });
});
