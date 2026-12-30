import { describe, expect, it, vi } from 'vitest';
import { MemoryNonceStore, verifyRequest, type VerifyRequestInput } from '../src/index.js';
import { signRequest } from '../src/testing/index.js';
import { canonicalString, hmac } from '../src/signing.js';
import { readApi } from './support.js';

interface Vector {
  id: string;
  method: 'POST' | 'GET';
  url: string;
  body_base64: string;
  signing_secrets: string[];
  canonical_string: string;
  headers: Record<string, string>;
  verifier_consumer: string;
  verifier_secrets: string[];
  verifier_now: number;
  verifier_seen_nonces: [string, string][];
  expect_valid: boolean;
  expect_reason: string;
}

const { vectors } = JSON.parse(readApi('fixtures/signing-vectors.json')) as { vectors: Vector[] };

const URL_ = 'https://voice.example.com/hooks/gossip';
const SECRET = 'test-callback-secret-0123456789abcdef';
const NOW = 1_796_724_930;

function input(overrides: Partial<VerifyRequestInput> = {}): VerifyRequestInput {
  const signed = signRequest({ url: URL_, body: { event: 'x' }, consumer: 'voice-core', secrets: [SECRET], timestamp: NOW });
  return {
    method: 'POST',
    url: URL_,
    headers: signed.headers,
    rawBody: signed.body,
    consumer: 'voice-core',
    secrets: [SECRET],
    nonceStore: new MemoryNonceStore({ now: () => NOW * 1000 }),
    now: () => NOW * 1000,
    ...overrides,
  };
}
const reason = async (i: VerifyRequestInput) => {
  const result = await verifyRequest(i);
  return result.ok ? 'ok' : result.reason;
};

describe('the contract vectors', () => {
  it('has vectors', () => expect(vectors.length).toBeGreaterThanOrEqual(14));

  it.each(vectors.map((v) => [v.id, v] as const))('%s', async (_id, v) => {
    const store = new MemoryNonceStore({ now: () => v.verifier_now * 1000 });
    for (const [consumer, nonce] of v.verifier_seen_nonces) store.add(`${consumer}:${nonce}`, 600);
    const result = await verifyRequest({
      method: v.method,
      url: v.url,
      headers: v.headers,
      rawBody: Buffer.from(v.body_base64, 'base64'),
      consumer: v.verifier_consumer,
      secrets: v.verifier_secrets,
      nonceStore: store,
      now: () => v.verifier_now * 1000,
    });
    expect(result.ok ? 'ok' : result.reason).toBe(v.expect_reason);
    expect(result.ok).toBe(v.expect_valid);
    if (!result.ok) expect(result.httpStatus).toBe(401);
  });

  it.each(vectors.filter((v) => v.expect_valid).map((v) => [v.id, v] as const))('%s: the builder signs the same', (_id, v) => {
    const h = v.headers;
    const body = Buffer.from(v.body_base64, 'base64');
    const canonical = canonicalString(v.method, v.url, h['X-Gossip-Timestamp']!, h['X-Gossip-Nonce']!, h['X-Gossip-Consumer']!, body);
    expect(canonical).toBe(v.canonical_string);
    expect(v.signing_secrets.map((s) => `v1=${hmac(s, canonical)}`).join(',')).toBe(h['X-Gossip-Signature']?.replaceAll(' ', ''));
  });
});

describe('verifyRequest', () => {
  it('accepts a Headers object, and a string or bytes as body', async () => {
    const base = input();
    expect(await reason({ ...base, headers: new Headers(base.headers as Record<string, string>) })).toBe('ok');
    expect(await reason({ ...input(), rawBody: Buffer.from('{"event":"x"}') })).toBe('ok');
  });

  it('refuses a second use of the same request', async () => {
    const base = input();
    expect(await reason(base)).toBe('ok');
    expect(await reason(base)).toBe('nonce_replayed');
  });

  it('spends no nonce on a request that is not genuine', async () => {
    const add = vi.fn(() => true);
    const forged = input({ nonceStore: { add }, secrets: ['another-secret-0123456789abcdef0123'] });
    expect(await reason(forged)).toBe('signature_mismatch');
    expect(add).not.toHaveBeenCalled();
  });

  it('fails closed, and tells it apart, when the store does not work', async () => {
    const broken = { add: () => Promise.reject(new Error('redis down')) };
    expect(await verifyRequest(input({ nonceStore: broken }))).toEqual({
      ok: false,
      reason: 'nonce_store_unavailable',
      httpStatus: 503,
    });
    // A store that answers nonsense is no "new nonce" either.
    const odd = { add: () => 'OK' as unknown as boolean };
    expect(await reason(input({ nonceStore: odd }))).toBe('nonce_replayed');
  });

  it('does not wait for a store that hangs, and lets the next attempt in', async () => {
    vi.useFakeTimers();
    try {
      const memory = new MemoryNonceStore({ now: () => NOW * 1000 });
      let slow = true;
      const add = async (key: string, ttl: number) => {
        if (slow) await new Promise((resolve) => setTimeout(resolve, 10_000));
        return memory.add(key, ttl);
      };
      for (const [options, ms] of [[{}, 1_500], [{ storeTimeoutMs: 200 }, 200]] as const) {
        let result: unknown;
        void verifyRequest(input({ nonceStore: { add }, ...options })).then((r) => (result = r));
        await vi.advanceTimersByTimeAsync(ms - 1);
        expect(result).toBeUndefined();
        await vi.advanceTimersByTimeAsync(1);
        expect(result).toEqual({ ok: false, reason: 'nonce_store_unavailable', httpStatus: 503 });
      }
      // The store took the nonces in the end. The edge signs each attempt with a new one.
      await vi.advanceTimersByTimeAsync(10_000);
      expect(memory.size).toBe(2);
      slow = false;
      expect(await reason(input({ nonceStore: { add } }))).toBe('ok');
    } finally {
      vi.useRealTimers();
    }
    await expect(verifyRequest(input({ storeTimeoutMs: Number.NaN }))).rejects.toThrow(/storeTimeoutMs/);
  });

  it('keeps a nonce at least as long as its timestamp stays acceptable', async () => {
    const add = vi.fn(() => true);
    await verifyRequest(input({ nonceStore: { add } }));
    expect(add).toHaveBeenLastCalledWith(expect.stringMatching(/^voice-core:[0-9a-f]{32}$/), 600);
    await verifyRequest(input({ nonceStore: { add }, toleranceS: 900 }));
    expect(add).toHaveBeenLastCalledWith(expect.any(String), 1800);
  });

  it('refuses repeated and malformed headers', async () => {
    const h = input().headers as Record<string, string>;
    const nonce = h['x-gossip-nonce']!;
    expect(await reason(input({ headers: { ...h, 'x-gossip-nonce': [nonce, nonce] } }))).toBe('missing_header');
    expect(await reason(input({ headers: { ...h, 'x-gossip-nonce': nonce.toUpperCase() + 'A' } }))).toBe('missing_header');
    expect(await reason(input({ headers: { ...h, 'x-gossip-timestamp': '1e9' } }))).toBe('bad_timestamp');
    expect(await reason(input({ headers: { ...h, 'x-gossip-signature': Array(6).fill('v1=00').join(',') } }))).toBe(
      'too_many_signatures',
    );
    expect(await reason(input({ headers: {} }))).toBe('missing_header');
  });

  it('throws for a wrong set-up instead of calling it an attack', async () => {
    await expect(verifyRequest(input({ secrets: [] }))).rejects.toThrow(TypeError);
    await expect(verifyRequest(input({ secrets: [''] }))).rejects.toThrow(TypeError);
    await expect(verifyRequest(input({ rawBody: { event: 'x' } as unknown as string }))).rejects.toThrow(/not a parsed body/);
  });
});
