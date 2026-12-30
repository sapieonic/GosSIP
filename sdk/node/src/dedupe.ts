import { checkNumber } from './options.js';

/**
 * State of an event while several replicas may receive it. Every step must be atomic.
 */
export interface EventStore {
  /**
   * Claims `eventId` for `leaseSeconds`. `claimed`: this caller must handle it. `busy`: somebody is
   * handling it now. `done`: it was handled.
   */
  claim(eventId: string, leaseSeconds: number): Promise<'claimed' | 'busy' | 'done'> | 'claimed' | 'busy' | 'done';
  /** Marks it handled and remembers that for `ttlSeconds`. */
  complete(eventId: string, ttlSeconds: number): Promise<void> | void;
  /** Gives the claim back after a failure, so that the next delivery is handled. */
  release(eventId: string): Promise<void> | void;
}

export interface OnceOptions {
  store: EventStore;
  /** How long a finished event is remembered, in whole seconds. Default 24 hours; the edge retries for 10 minutes. */
  ttlSeconds?: number;
  /** Longest time a handler may take before another delivery may try, in whole seconds. Default 60 s. */
  leaseSeconds?: number;
}

/**
 * Runs `handler` once per event. The edge delivers an event again (same `event_id`, new nonce) when
 * it got no 2xx in time, even if the first delivery was handled.
 *
 * - `handled` and `duplicate`: answer 2xx.
 * - `busy`: another delivery of the same event is being handled right now. Answer 503: if that one
 *   fails, the edge must send the event once more.
 *
 * An error of the handler gives the claim back and is thrown on: answer 5xx.
 */
export async function handleOnce(
  eventId: string,
  handler: () => Promise<void> | void,
  options: OnceOptions,
): Promise<'handled' | 'duplicate' | 'busy'> {
  const { store } = options;
  const leaseSeconds = checkNumber('handleOnce', 'leaseSeconds', options.leaseSeconds ?? 60, { integer: true });
  const ttlSeconds = checkNumber('handleOnce', 'ttlSeconds', options.ttlSeconds ?? 86_400, { integer: true });
  const claim = await store.claim(eventId, leaseSeconds);
  if (claim === 'done') return 'duplicate';
  if (claim === 'busy') return 'busy';
  try {
    await handler();
  } catch (error) {
    try {
      await store.release(eventId);
    } catch {
      // The lease runs out by itself; the handler's error is the one that matters.
    }
    throw error;
  }
  try {
    await store.complete(eventId, ttlSeconds);
  } catch {
    // The work is done, so the answer must be 2xx: an error here would make the edge send the
    // event again and the work would be done twice once the lease has run out.
  }
  return 'handled';
}

/** Keeps events in this process; enough for one replica, and for tests. */
export class MemoryEventStore implements EventStore {
  readonly #events = new Map<string, { done: boolean; expires: number }>();
  readonly #maxEntries: number;
  readonly #now: () => number;

  /** @param options.maxEntries Default 100 000; beyond it the oldest events are forgotten. */
  constructor(options: { maxEntries?: number; now?: () => number } = {}) {
    this.#maxEntries = checkNumber('MemoryEventStore', 'maxEntries', options.maxEntries ?? 100_000, { integer: true });
    this.#now = options.now ?? Date.now;
  }

  claim(eventId: string, leaseSeconds: number): 'claimed' | 'busy' | 'done' {
    const known = this.#events.get(eventId);
    if (known && known.expires > this.#now()) return known.done ? 'done' : 'busy';
    this.#put(eventId, false, leaseSeconds);
    return 'claimed';
  }

  complete(eventId: string, ttlSeconds: number): void {
    this.#put(eventId, true, ttlSeconds);
  }

  release(eventId: string): void {
    this.#events.delete(eventId);
  }

  #put(eventId: string, done: boolean, seconds: number): void {
    this.#events.delete(eventId);
    this.#events.set(eventId, { done, expires: this.#now() + seconds * 1000 });
    for (const [id, entry] of this.#events) {
      if (this.#events.size <= this.#maxEntries && entry.expires > this.#now()) break;
      this.#events.delete(id);
    }
  }
}

/** The Redis commands the event store needs; `ioredis` clients fit as they are. */
export interface RedisEvents {
  set(key: string, value: string, ex: 'EX', seconds: number, nx: 'NX'): Promise<unknown>;
  set(key: string, value: string, ex: 'EX', seconds: number): Promise<unknown>;
  get(key: string): Promise<string | null>;
  del(key: string): Promise<unknown>;
}

/** Shares events between replicas through Redis. */
export class RedisEventStore implements EventStore {
  readonly #redis: RedisEvents;
  readonly #prefix: string;

  constructor(redis: RedisEvents, options: { prefix?: string } = {}) {
    this.#redis = redis;
    this.#prefix = options.prefix ?? 'gossip:event:';
  }

  async claim(eventId: string, leaseSeconds: number): Promise<'claimed' | 'busy' | 'done'> {
    const key = this.#prefix + eventId;
    if ((await this.#redis.set(key, 'busy', 'EX', leaseSeconds, 'NX')) === 'OK') return 'claimed';
    // Gone in between means the other delivery failed or its lease ran out: let the edge retry.
    return (await this.#redis.get(key)) === 'done' ? 'done' : 'busy';
  }

  async complete(eventId: string, ttlSeconds: number): Promise<void> {
    await this.#redis.set(this.#prefix + eventId, 'done', 'EX', ttlSeconds);
  }

  async release(eventId: string): Promise<void> {
    await this.#redis.del(this.#prefix + eventId);
  }
}
