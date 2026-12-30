import { describe, expect, it, vi } from 'vitest';
import { handleOnce, MemoryEventStore, MemoryNonceStore, RedisEventStore, RedisNonceStore } from '../src/index.js';

/** The few commands the stores use, with expiry on a clock the test moves. */
class FakeRedis {
  now = 0;
  readonly data = new Map<string, { value: string; expires: number }>();

  async set(key: string, value: string, _ex: 'EX', seconds: number, nx?: 'NX'): Promise<'OK' | null> {
    if (nx && (await this.get(key)) !== null) return null;
    this.data.set(key, { value, expires: this.now + seconds * 1000 });
    return 'OK';
  }
  async get(key: string): Promise<string | null> {
    const entry = this.data.get(key);
    return entry && entry.expires > this.now ? entry.value : null;
  }
  /** The one script in use: delete the key if it still has this value. */
  async eval(script: string, keys: number, key: string, value: string): Promise<number> {
    expect([script.match(/'(GET|DEL)', KEYS\[1\]/g)?.length, keys]).toEqual([2, 1]);
    return (await this.get(key)) === value && this.data.delete(key) ? 1 : 0;
  }
}

describe('MemoryNonceStore', () => {
  it('remembers a key for its lifetime and then drops it', () => {
    let now = 0;
    const store = new MemoryNonceStore({ now: () => now });
    expect(store.add('a', 10)).toBe(true);
    now = 9_999;
    expect(store.add('a', 10)).toBe(false);
    now = 10_000;
    expect(store.add('b', 10)).toBe(true);
    expect(store.size).toBe(1);
    expect(store.add('a', 10)).toBe(true);
  });

  it('refuses when full rather than forget a live nonce', () => {
    let now = 0;
    const store = new MemoryNonceStore({ maxEntries: 2, now: () => now });
    store.add('a', 10);
    store.add('b', 10);
    expect(() => store.add('c', 10)).toThrow(/full/);
    expect(store.add('a', 10)).toBe(false);
    now = 10_000;
    expect(store.add('c', 10)).toBe(true);
  });
});

describe('RedisNonceStore', () => {
  it('uses one atomic SET NX with a lifetime', async () => {
    const redis = new FakeRedis();
    const set = vi.spyOn(redis, 'set');
    const store = new RedisNonceStore(redis, { prefix: 'p:' });
    expect(await store.add('a', 600)).toBe(true);
    expect(await store.add('a', 600)).toBe(false);
    expect(set).toHaveBeenCalledWith('p:a', '1', 'EX', 600, 'NX');
  });

  it('rejects on errors and on replies it does not know', async () => {
    await expect(new RedisNonceStore({ set: () => Promise.reject(new Error('down')) }).add('a', 1)).rejects.toThrow('down');
    await expect(new RedisNonceStore({ set: async () => undefined }).add('a', 1)).rejects.toThrow(/unexpected/);
  });
});

describe.each(['memory', 'redis'] as const)('handleOnce with the %s store', (kind) => {
  function setUp() {
    const redis = new FakeRedis();
    const store = kind === 'redis' ? new RedisEventStore(redis) : new MemoryEventStore({ now: () => redis.now });
    return { clock: redis, options: { store, ttlSeconds: 100, leaseSeconds: 10 } };
  }

  it('runs the handler once, until the event is forgotten', async () => {
    const { clock, options } = setUp();
    const handler = vi.fn();
    expect(await handleOnce('evt_1', handler, options)).toBe('handled');
    expect(await handleOnce('evt_1', handler, options)).toBe('duplicate');
    expect(await handleOnce('evt_2', handler, options)).toBe('handled');
    clock.now = 100_000;
    expect(await handleOnce('evt_1', handler, options)).toBe('handled');
    expect(handler).toHaveBeenCalledTimes(3);
  });

  it('is busy while another delivery is at work, and takes over when its lease ran out', async () => {
    const { clock, options } = setUp();
    let finish = () => {};
    const first = handleOnce('evt_1', () => new Promise<void>((r) => (finish = r)), options);
    await vi.waitFor(async () => expect(await options.store.claim('evt_1', 10, 'other')).toBe('busy'));
    expect(await handleOnce('evt_1', () => {}, options)).toBe('busy');
    clock.now = 10_000;
    expect(await handleOnce('evt_1', () => {}, options)).toBe('handled');
    finish();
    expect(await first).toBe('handled');
  });

  it.each(['is still at work', 'is done'])('a handler that fails after its lease ran out leaves the claim of its successor, which %s', async (state) => {
    const { clock, options } = setUp();
    let fail = (_: Error) => {};
    const late = handleOnce('evt_1', () => new Promise<void>((_, reject) => (fail = reject)), options);
    await vi.waitFor(async () => expect(await options.store.claim('evt_1', 10, 'other')).toBe('busy'));
    clock.now = 10_000;
    let finish = () => {};
    const successor = handleOnce('evt_1', () => new Promise<void>((resolve) => (finish = resolve)), options);
    if (state === 'is done') {
      await vi.waitFor(async () => (finish(), await Promise.race([successor, Promise.reject(new Error('not yet'))])));
    }
    fail(new Error('late'));
    await expect(late).rejects.toThrow('late');
    const handler = vi.fn();
    expect(await handleOnce('evt_1', handler, options)).toBe(state === 'is done' ? 'duplicate' : 'busy');
    expect(handler).not.toHaveBeenCalled();
    finish();
    expect(await successor).toBe('handled');
  });

  it('gives the event back when the handler fails', async () => {
    const { options } = setUp();
    await expect(handleOnce('evt_1', () => Promise.reject(new Error('db')), options)).rejects.toThrow('db');
    expect(await handleOnce('evt_1', () => {}, options)).toBe('handled');
  });
});

it('answers handled when only the bookkeeping afterwards failed', async () => {
  const store = {
    claim: () => 'claimed' as const,
    complete: () => Promise.reject(new Error('down')),
    release: () => Promise.reject(new Error('down')),
  };
  expect(await handleOnce('evt_1', () => {}, { store })).toBe('handled');
  await expect(handleOnce('evt_1', () => Promise.reject(new Error('db')), { store })).rejects.toThrow('db');
});

it('MemoryEventStore forgets the oldest events beyond its size', () => {
  const store = new MemoryEventStore({ maxEntries: 2 });
  for (const id of ['a', 'b', 'c']) store.complete(id, 100);
  expect(store.claim('a', 1, 't')).toBe('claimed');
  expect(store.claim('c', 1, 't')).toBe('done');
});
