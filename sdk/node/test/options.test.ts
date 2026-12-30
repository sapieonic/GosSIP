import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  answerInboundOffer,
  GossipClient,
  GossipInputError,
  handleOnce,
  type InboundOfferCallback,
  MediaCallRegistry,
  MediaSession,
  type MediaSocket,
  MemoryEventStore,
  MemoryNonceStore,
  TrunkSync,
  verifyRequest,
} from '../src/index.js';
import { FakeEdge, signRequest } from '../src/testing/index.js';
import { clientFor, failure, fixture, number, trunk } from './support.js';

/** What `Number(process.env.X)` and arithmetic with it can give. */
const BAD = [Number.NaN, 0, -1, Number.POSITIVE_INFINITY];

afterEach(() => void vi.useRealTimers());

describe('a numeric option that is not a usable number is refused', () => {
  const edge = new FakeEdge();
  const client = clientFor(edge);
  const dial = { to: number(2), from: number(1), trunk_id: 'main', stream_url: 'wss://voice.example.com/m' };

  it.each(['timeoutMs', 'dialTimeoutMs'])('GossipClient %s', (name) => {
    for (const value of BAD) {
      expect(() => new GossipClient({ baseUrl: 'http://edge.example.com', token: 't', [name]: value })).toThrow(GossipInputError);
    }
  });

  it('of one request, before anything is sent', async () => {
    edge.setTrunk('main', trunk());
    for (const value of BAD) {
      const errors = [
        await failure(client.health({ timeoutMs: value })),
        await failure(client.calls.create(dial, { timeoutMs: value })),
        await failure(client.calls.create(dial, { recoverMs: value })),
        await failure(client.trunks.list({ limit: value })),
      ];
      for (const error of errors) expect(error).toMatchObject({ code: 'invalid_input', outcome: 'not_sent' });
    }
    expect(edge.requests).toEqual([]);
  });

  it.each(['checkIntervalMs', 'retryBaseMs', 'retryMaxMs', 'authRetryMs', 'concurrency', 'sourceTimeoutMs'])('TrunkSync %s', (name) => {
    for (const value of BAD) {
      expect(() => new TrunkSync({ client, consumer: 'voice-core', source: async () => ({ trunks: [] }), [name]: value })).toThrow(
        new RegExp(`TrunkSync: ${name} must be a`),
      );
    }
  });

  it.each(['reconnectWindowMs', 'rememberEndedMs', 'maxRemembered', 'maxBufferedBytes', 'maxMessageBytes', 'pingIntervalMs', 'idleTimeoutMs', 'startTimeoutMs', 'closeTimeoutMs'])(
    'MediaCallRegistry %s',
    (name) => {
      for (const value of BAD) expect(() => new MediaCallRegistry({ [name]: value })).toThrow(RangeError);
    },
  );

  it('MediaSession, the stores, handleOnce and offers', async () => {
    const offer = fixture('callback-inbound-offer') as unknown as InboundOfferCallback;
    for (const value of BAD) {
      expect(() => new MediaSession({} as MediaSocket, { idleTimeoutMs: value })).toThrow(RangeError);
      expect(() => new MemoryNonceStore({ maxEntries: value })).toThrow(RangeError);
      expect(() => new MemoryEventStore({ maxEntries: value })).toThrow(RangeError);
      const store = new MemoryEventStore();
      const handler = vi.fn();
      await expect(handleOnce('e', handler, { store, leaseSeconds: value })).rejects.toThrow(RangeError);
      await expect(handleOnce('e', handler, { store, ttlSeconds: value })).rejects.toThrow(RangeError);
      expect(handler).not.toHaveBeenCalled();
      if (value !== 0) await expect(answerInboundOffer(offer, vi.fn(), { marginMs: value })).rejects.toThrow(RangeError);
    }
  });
});

describe('verifyRequest fails closed', () => {
  const url = 'https://voice.example.com/events';
  const secrets = ['secret'];
  const { headers, body } = signRequest({ url, body: { event: 'x' }, consumer: 'c', secrets, timestamp: 1_000 });
  const verify = (extra: object) =>
    verifyRequest({ method: 'POST', url, headers, rawBody: body, consumer: 'c', secrets, nonceStore: new MemoryNonceStore(), ...extra });

  it('with a tolerance that is not a number', async () => {
    for (const toleranceS of [...BAD, 1e9]) await expect(verify({ toleranceS })).rejects.toThrow(TypeError);
  });

  it('with a clock that is not a number', async () => {
    expect(await verify({ now: () => Number.NaN })).toMatchObject({ ok: false, reason: 'timestamp_out_of_window' });
  });
});
