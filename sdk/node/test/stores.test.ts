import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { type EventStore, handleOnce, MemoryEventStore, MemoryNonceStore, RedisEventStore, RedisNonceStore } from '../src/index.js';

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
    const working = vi.fn(() => new Promise<void>((r) => (finish = r)));
    const first = handleOnce('evt_1', working, options);
    await vi.waitFor(() => expect(working).toHaveBeenCalled());
    expect(await options.store.claim('evt_1', 10, 'other')).toBe('busy');
    expect(await handleOnce('evt_1', () => {}, options)).toBe('busy');
    clock.now = 10_000;
    expect(await handleOnce('evt_1', () => {}, options)).toBe('handled');
    finish();
    expect(await first).toBe('handled');
  });

  it.each(['is still at work', 'is done'])('a handler that fails after its lease ran out leaves the claim of its successor, which %s', async (state) => {
    const { clock, options } = setUp();
    let fail = (_: Error) => {};
    const working = vi.fn(() => new Promise<void>((_, reject) => (fail = reject)));
    const late = handleOnce('evt_1', working, options);
    await vi.waitFor(() => expect(working).toHaveBeenCalled());
    clock.now = 10_000;
    let finish = () => {};
    const next = vi.fn(() => new Promise<void>((resolve) => (finish = resolve)));
    const successor = handleOnce('evt_1', next, options);
    await vi.waitFor(() => expect(next).toHaveBeenCalled());
    if (state === 'is done') {
      finish();
      await successor;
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

describe('a store that hangs', () => {
  beforeEach(() => void vi.useFakeTimers());
  afterEach(() => void vi.useRealTimers());
  const never = () => new Promise<never>(() => {});
  const settled = async (work: Promise<unknown>, ms: number): Promise<unknown> => {
    let result: unknown = 'pending';
    work.then((r) => (result = r), (e: Error) => (result = e));
    await vi.advanceTimersByTimeAsync(ms);
    return result;
  };

  it('fails a delivery before the handler ran, after 1.5 s or as configured', async () => {
    const handler = vi.fn();
    const store = { claim: never, complete: never, release: never };
    const work = handleOnce('evt_1', handler, { store });
    expect(await settled(work, 1_499)).toBe('pending');
    expect(await settled(work, 1)).toBeInstanceOf(Error);
    expect(await settled(handleOnce('evt_1', handler, { store, storeTimeoutMs: 100 }), 100)).toBeInstanceOf(Error);
    expect(handler).not.toHaveBeenCalled();
  });

  it('a claim that is granted too late is given back, so the next delivery is handled at once', async () => {
    const memory = new MemoryEventStore();
    let slow = true;
    const store: EventStore = {
      claim: async (...args) => {
        if (slow) await new Promise((resolve) => setTimeout(resolve, 3_000));
        return memory.claim(...args);
      },
      complete: (...args) => memory.complete(...args),
      release: (...args) => memory.release(...args),
    };
    expect(await settled(handleOnce('evt_1', () => {}, { store }), 1_500)).toBeInstanceOf(Error);
    await vi.advanceTimersByTimeAsync(2_000);
    slow = false;
    expect(await handleOnce('evt_1', () => {}, { store })).toBe('handled');
  });

  it.each(['at once', 'after a moment'])('a claim that was granted although the client reports an error is given back %s', async (when) => {
    const memory = new MemoryEventStore();
    let failing = true;
    const store: EventStore = {
      claim: async (...args) => {
        const claim = memory.claim(...args);
        if (!failing) return claim;
        if (when !== 'at once') await new Promise((resolve) => setTimeout(resolve, 1_000));
        throw new Error('Command timed out'); // ioredis with a commandTimeout
      },
      complete: (...args) => memory.complete(...args),
      release: (...args) => memory.release(...args),
    };
    const handler = vi.fn();
    expect(await settled(handleOnce('evt_1', handler, { store }), 1_000)).toMatchObject({ message: 'Command timed out' });
    failing = false;
    expect(await handleOnce('evt_1', handler, { store })).toBe('handled');
    expect(handler).toHaveBeenCalledTimes(1);
  });

  it('an error of a claim gives nobody else\'s claim back', async () => {
    const memory = new MemoryEventStore();
    expect(memory.claim('evt_1', 60, 'another replica')).toBe('claimed');
    const store: EventStore = {
      claim: () => Promise.reject(new Error('Command timed out')),
      complete: (...args) => memory.complete(...args),
      release: (...args) => memory.release(...args),
    };
    await expect(handleOnce('evt_1', () => {}, { store })).rejects.toThrow('timed out');
    expect(memory.claim('evt_1', 60, 'third')).toBe('busy');
  });

  it('does not hold up the answer once the handler is done, or has failed', async () => {
    const store = { claim: () => 'claimed' as const, complete: never, release: never };
    expect(await settled(handleOnce('evt_1', () => {}, { store }), 1_500)).toBe('handled');
    const failed = handleOnce('evt_1', () => Promise.reject(new Error('db')), { store });
    expect(await settled(failed, 1_500)).toMatchObject({ message: 'db' });
  });
});
