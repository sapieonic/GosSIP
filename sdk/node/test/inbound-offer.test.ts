import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  answerInboundOffer,
  checkOfferAnswer,
  type InboundOfferAnswer,
  type InboundOfferCallback,
  OfferAnswerError,
  rejectAnswer,
  streamAnswer,
} from '../src/index.js';
import { schemaProblem } from './media/schema.js';
import { fixture } from './support.js';

const offer = fixture('callback-inbound-offer') as unknown as InboundOfferCallback;
const STREAM = 'wss://voice.example.com/media?t=1';
const inSchema = (answer: unknown) => schemaProblem('inbound-offer-response.json', JSON.parse(JSON.stringify(answer)));

describe('offer answers', () => {
  it('accepts the fixtures', () => {
    for (const name of ['inbound-offer-response-stream', 'inbound-offer-response-reject']) {
      expect(() => checkOfferAnswer(fixture(name) as unknown as InboundOfferAnswer)).not.toThrow();
    }
  });

  it('builds answers the schema accepts', () => {
    expect(inSchema(rejectAnswer())).toBeUndefined();
    expect(inSchema(rejectAnswer(486, 'ref'))).toBeUndefined();
    const full = streamAnswer({
      stream_url: STREAM,
      stream_params: { lead: 'L-1' },
      max_duration_s: 600,
      record: true,
      client_ref: 'r',
      callback_urls: { hangup: 'https://voice.example.com/h' },
    });
    expect(inSchema(full)).toBeUndefined();
    expect(inSchema(streamAnswer({ stream_url: STREAM, client_ref: undefined }))).toBeUndefined();
  });

  const bad: [string, unknown][] = [
    ['action', { action: 'accept' }],
    ['stream_url', { action: 'stream' }],
    ['stream_url', { action: 'stream', stream_url: 'https://voice.example.com' }],
    ['stream_url', { action: 'stream', stream_url: 'WSS://voice.example.com' }],
    ['sip_status', { action: 'stream', stream_url: STREAM, sip_status: 486 }],
    ['max_duration_s', { action: 'stream', stream_url: STREAM, max_duration_s: 5 }],
    ['record', { action: 'stream', stream_url: STREAM, record: 'yes' }],
    ['client_ref', { action: 'reject', client_ref: 'x'.repeat(129) }],
    ['sip_status', { action: 'reject', sip_status: 500 }],
    ['stream_params', { action: 'stream', stream_url: STREAM, stream_params: { 'a b': '1' } }],
    ['stream_params.a', { action: 'stream', stream_url: STREAM, stream_params: { a: 1 } }],
    ['callback_urls', { action: 'stream', stream_url: STREAM, callback_urls: { offer: 'https://voice.example.com' } }],
    ['callback_urls.default', { action: 'stream', stream_url: STREAM, callback_urls: { default: 'ftp://voice.example.com' } }],
  ];
  it.each(bad)('refuses a wrong %s, as the schema does', (field, answer) => {
    expect(inSchema(answer)).toBeDefined();
    let thrown: unknown;
    try {
      checkOfferAnswer(answer as InboundOfferAnswer);
    } catch (error) {
      thrown = error;
    }
    expect(thrown).toBeInstanceOf(OfferAnswerError);
    expect((thrown as OfferAnswerError).field).toBe(field);
    expect(String(thrown)).not.toContain('voice.example.com');
  });
});

describe('answerInboundOffer', () => {
  beforeEach(() => void vi.useFakeTimers());
  afterEach(() => void vi.useRealTimers());

  it('returns the decision', async () => {
    const answer = streamAnswer({ stream_url: STREAM });
    expect(await answerInboundOffer(offer, () => answer)).toEqual({ status: 200, body: answer, result: 'answered' });
    expect(vi.getTimerCount()).toBe(0);
  });

  it('gives up before the edge does and aborts the decision', async () => {
    let aborted = false;
    const done = answerInboundOffer(
      { ...offer, occurred_at: '2026-12-08T10:00:00.000Z', offer_deadline_at: '2026-12-08T10:00:02.000Z' },
      (_o, signal) => new Promise((_r, reject) => signal.addEventListener('abort', () => ((aborted = true), reject(new Error('late'))))),
    );
    await vi.advanceTimersByTimeAsync(1_499);
    expect(aborted).toBe(false);
    await vi.advanceTimersByTimeAsync(1);
    expect(await done).toEqual({ status: 503, body: undefined, result: 'timeout' });
    expect(aborted).toBe(true);
  });

  it('counts the time since the request arrived: a slow nonce store eats into the decision, not into the margin', async () => {
    const receivedAtMs = performance.now();
    await vi.advanceTimersByTimeAsync(1_400);
    let result: unknown;
    const four = { ...offer, occurred_at: '2026-12-08T10:00:00.000Z', offer_deadline_at: '2026-12-08T10:00:04.000Z' };
    void answerInboundOffer(four, () => new Promise(() => {}), { receivedAtMs }).then((r) => (result = r.result));
    await vi.advanceTimersByTimeAsync(2_099);
    expect(result).toBeUndefined();
    await vi.advanceTimersByTimeAsync(1);
    expect(result).toBe('timeout');
    // The wall clock is another clock.
    await expect(answerInboundOffer(offer, () => rejectAnswer(), { receivedAtMs: 1e15 })).rejects.toThrow(/receivedAtMs/);
  });

  it('a decision that fails after the time was up disturbs nobody', async () => {
    const unhandled = vi.fn();
    process.on('unhandledRejection', unhandled);
    const done = answerInboundOffer(offer, () => new Promise((_r, reject) => setTimeout(() => reject(new Error('late')), 60_000)));
    await vi.advanceTimersByTimeAsync(3_500);
    expect((await done).result).toBe('timeout');
    await vi.advanceTimersByTimeAsync(60_000);
    vi.useRealTimers();
    await new Promise((resolve) => setImmediate(resolve));
    process.off('unhandledRejection', unhandled);
    expect(unhandled).not.toHaveBeenCalled();
  });

  it('answers 503 when the decision throws or is not valid', async () => {
    const boom = new Error('boom');
    const thrown = await answerInboundOffer(offer, () => Promise.reject(boom));
    expect(thrown).toMatchObject({ status: 503, body: undefined, result: 'failed', error: boom });
    const invalid = await answerInboundOffer(offer, () => ({ action: 'reject', sip_status: 500 }) as unknown as InboundOfferAnswer);
    expect(invalid.error).toBeInstanceOf(OfferAnswerError);
  });
});
