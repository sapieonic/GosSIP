import { request as httpRequest } from 'node:http';
import type { AddressInfo } from 'node:net';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { WebSocket } from 'ws';
import { createVoiceService, type VoiceServiceOptions } from '../examples/voice-service.js';
import { type InboundOfferAnswer, MEDIA_SUBPROTOCOL, MemoryEventStore, MemoryNonceStore, type NonceStore, streamAnswer } from '../src/index.js';
import { FakeEdge, newId, type SignedRequest, signRequest } from '../src/testing/index.js';
import { fixture, freePort, number, readApi, recordingLogger, trunk } from './support.js';

// The service of the README, over real sockets. An unhandled rejection anywhere fails the run.

const closers: (() => Promise<unknown>)[] = [];
afterEach(async () => {
  for (const close of closers.splice(0)) await close();
});

async function setUp(overrides: Partial<VoiceServiceOptions> = {}) {
  const port = await freePort();
  const publicUrl = `http://127.0.0.1:${port}`;
  const edge = new FakeEdge({ callbackUrl: `${publicUrl}/events` });
  const onEvent = vi.fn(async () => {});
  const service = createVoiceService({
    edgeUrl: await edge.listen(),
    token: edge.token,
    consumer: edge.consumer,
    secrets: edge.secrets,
    publicUrl,
    nonces: new MemoryNonceStore(),
    events: new MemoryEventStore(),
    loadTrunks: async () => ({
      trunks: [{ id: 'main', config: trunk() }],
      dids: [{ number: number(1), config: { trunk_id: 'main' } }],
    }),
    onEvent,
    onOffer: async () => streamAnswer({ stream_url: 'wss://voice.example.com/media' }),
    onEdgeRestart: () => {},
    logger: recordingLogger(),
    ...overrides,
  });
  await new Promise<void>((resolve) => service.server.listen(port, '127.0.0.1', resolve));
  service.start();
  closers.push(() => service.stop(), () => edge.close());
  const sign = (path: string, body?: unknown, method: 'POST' | 'GET' = 'POST') =>
    signRequest({ method, url: `${publicUrl}${path}`, body, consumer: edge.consumer, secrets: edge.secrets });
  const post = async (path: string, request: SignedRequest) => {
    const { headers, body } = request;
    const response = await fetch(publicUrl + path, { method: 'POST', headers, body });
    return { status: response.status, text: await response.text() };
  };
  /** Opens the media socket; resolves to it or to the HTTP status of the refusal. */
  const connect = (path: string, signed = true) => {
    const url = `${publicUrl.replace('http', 'ws')}${path}`;
    const { headers } = signRequest({ method: 'GET', url, consumer: edge.consumer, secrets: signed ? edge.secrets : ['x'] });
    const socket = new WebSocket(url, MEDIA_SUBPROTOCOL, { headers });
    return new Promise<WebSocket | number>((resolve) => {
      socket.once('open', () => resolve(socket));
      socket.once('unexpected-response', (_req, res) => resolve(res.statusCode ?? 0));
      socket.on('error', () => {});
    });
  };
  return { edge, service, sign, post, connect, onEvent };
}
const hangup = () => ({ ...fixture('callback-hangup-busy'), event_id: newId('evt') });

describe('the voice service of the README', () => {
  it('syncs at start and after edge-started, dials and gets the callbacks', async () => {
    const restarted = vi.fn();
    const { edge, service, onEvent } = await setUp({ onEdgeRestart: restarted });
    await vi.waitFor(() => expect(edge.numbers).toEqual({ [number(1)]: 'main' }));
    const { call } = await service.dial('attempt-1', number(5), number(1), 'main');
    await edge.answer(call.id);
    await edge.end(call.id);
    expect(onEvent.mock.calls.flat().map((e: unknown) => (e as { event: string }).event)).toEqual(['ringing', 'answer', 'hangup']);

    const old = edge.bootId;
    edge.restart();
    expect(await edge.sendEdgeStarted()).toBe(204);
    await vi.waitFor(() => expect(edge.numbers).toEqual({ [number(1)]: 'main' }));
    expect(restarted).toHaveBeenCalledWith(old);
    // It is a hint for the sync, not an event of a call.
    expect(onEvent).toHaveBeenCalledTimes(3);
  });

  it('handles a repeated delivery once and answers 204 to events it does not know', async () => {
    const { edge, onEvent } = await setUp();
    const event = hangup();
    expect(await edge.deliver(event)).toBe(204);
    expect(await edge.deliver(event, { attempt: 2 })).toBe(204);
    expect(onEvent).toHaveBeenCalledTimes(1);
    expect(await edge.deliver({ event: 'brand-new', event_id: newId('evt') })).toBe(204);
  });

  it('handles a final callback once that the edge sends twice, the second one while the first is at work', async () => {
    // After a failure of its own the edge repeats a hangup, with the same event_id, rather than lose it.
    let finish = () => {};
    const onEvent = vi.fn(() => new Promise<void>((resolve) => (finish = resolve)));
    const { edge } = await setUp({ onEvent });
    const event = hangup();
    const first = edge.deliver(event);
    await vi.waitFor(() => expect(onEvent).toHaveBeenCalledTimes(1));
    expect(await edge.deliver(event)).toBe(503); // comes again
    finish();
    expect(await first).toBe(204);
    expect(await edge.deliver(event, { attempt: 2 })).toBe(204);
    expect(onEvent).toHaveBeenCalledTimes(1);
  });

  it('answers 503 when the handler fails, and handles the next delivery', async () => {
    const onEvent = vi.fn().mockRejectedValueOnce(new Error('database'));
    const { edge } = await setUp({ onEvent });
    const event = hangup();
    expect(await edge.deliver(event)).toBe(503);
    expect(await edge.deliver(event, { attempt: 2 })).toBe(204);
    expect(onEvent).toHaveBeenCalledTimes(2);
  });

  it('answers an offer, and 503 when there is no answer', async () => {
    const onOffer = vi.fn<VoiceServiceOptions['onOffer']>(async () => streamAnswer({ stream_url: 'wss://voice.example.com/media' }));
    const { sign, post } = await setUp({ onOffer });
    const offer = JSON.parse(readApi('fixtures/callback-inbound-offer.json')) as object;
    const answered = await post('/offers', sign('/offers', offer));
    expect(answered.status).toBe(200);
    expect(JSON.parse(answered.text)).toEqual({ action: 'stream', stream_url: 'wss://voice.example.com/media' });
    onOffer.mockRejectedValueOnce(new Error('database'));
    const another = { ...offer, event_id: newId('evt') };
    expect(await post('/offers', sign('/offers', another))).toEqual({ status: 503, text: '' });
  });

  it('decides once about an offer that arrives twice', async () => {
    let decide = (_: InboundOfferAnswer) => {};
    const onOffer = vi.fn<VoiceServiceOptions['onOffer']>(() => new Promise((resolve) => (decide = resolve)));
    const { sign, post } = await setUp({ onOffer });
    const offer = fixture('callback-inbound-offer');
    // The second request comes while the first is still being answered, and once more after that.
    const both = [post('/offers', sign('/offers', offer)), post('/offers', sign('/offers', offer))];
    await vi.waitFor(() => expect(onOffer).toHaveBeenCalled());
    await new Promise((resolve) => setTimeout(resolve, 50));
    decide(streamAnswer({ stream_url: 'wss://voice.example.com/media?n=1' }));
    const [first, second] = await Promise.all(both);
    expect(second).toEqual(first);
    expect(first?.status).toBe(200);
    expect(await post('/offers', sign('/offers', offer))).toEqual(first);
    expect(onOffer).toHaveBeenCalledTimes(1);
  });

  it('refuses what is not signed for exactly this address', async () => {
    const { sign, post, connect, onEvent } = await setUp();
    const signed = sign('/events', hangup());
    expect((await post('/offers', signed)).status).toBe(401);
    expect((await post('/events', { ...signed, body: signed.body.replace('486', '200') })).status).toBe(401);
    expect((await post('/other', signed)).status).toBe(404);
    expect(await connect('/media', false)).toBe(401);
    expect(await connect('/elsewhere')).toBe(404);
    expect(onEvent).not.toHaveBeenCalled();
  });

  it('accepts a signed media socket and hands it to the registry', async () => {
    const { service, connect } = await setUp();
    const socket = await connect('/media?t=1');
    expect(socket).toBeInstanceOf(WebSocket);
    const start = fixture('ws-start');
    (socket as WebSocket).send(JSON.stringify(start));
    await vi.waitFor(() => expect(service.media.get(start['call_id'] as string)).toBeDefined());
  });

  it.each<[string, NonceStore['add']]>([
    ['rejects', () => Promise.reject(new Error('redis down'))],
    ['throws', () => { throw new Error('redis down'); }],
  ])('answers 503 on every path while the nonce store %s', async (_name, add) => {
    const { edge, sign, post, connect, onEvent } = await setUp({ nonces: { add } });
    expect(await edge.deliver(hangup())).toBe(503);
    expect((await post('/offers', sign('/offers', fixture('callback-inbound-offer')))).status).toBe(503);
    expect(await connect('/media')).toBe(503);
    expect(onEvent).not.toHaveBeenCalled();
  });

  it('answers in time while Redis hangs, and lets the edge try again', async () => {
    const never = () => new Promise<never>(() => {});
    const { edge, sign, post, connect, onEvent } = await setUp({ nonces: { add: never } });
    const started = performance.now();
    const statuses = await Promise.all([edge.deliver(hangup()), post('/offers', sign('/offers', fixture('callback-inbound-offer'))), connect('/media')]);
    expect(statuses).toEqual([503, { status: 503, text: '' }, 503]);
    // The edge gives a media socket 3 s, an offer 4 s and a callback 5 s.
    expect(performance.now() - started).toBeLessThan(2_900);
    const second = await setUp({ events: { claim: never, complete: never, release: never } });
    expect(await second.edge.deliver(hangup())).toBe(503);
    expect(onEvent).not.toHaveBeenCalled();
  });

  it('sends edge-started back while it stops, and goes on answering open connections', async () => {
    const { edge, service, sign } = await setUp();
    await vi.waitFor(() => expect(edge.numbers).toEqual({ [number(1)]: 'main' }));
    const { port } = service.server.address() as AddressInfo;
    // One connection with a request on its way when the service is told to stop.
    const request = sign('/events', edge.edgeStarted());
    const req = httpRequest({ port, host: '127.0.0.1', path: '/events', method: 'POST', headers: { ...request.headers, 'content-length': Buffer.byteLength(request.body) } });
    const status = new Promise((resolve, reject) => req.on('response', (res) => resolve(res.resume().statusCode)).on('error', reject));
    req.write(request.body.slice(0, 5));
    await new Promise((resolve) => setTimeout(resolve, 50));
    const stopped = service.stop();
    await new Promise((resolve) => setTimeout(resolve, 20));
    req.end(request.body.slice(5));
    expect(await status).toBe(503);
    await stopped;
  });

  it('answers 503 while the event store is down', async () => {
    const down = () => Promise.reject(new Error('redis down'));
    const { edge, onEvent } = await setUp({ events: { claim: down, complete: down, release: down } });
    expect(await edge.deliver(hangup())).toBe(503);
    expect(onEvent).not.toHaveBeenCalled();
  });
});
