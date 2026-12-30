import { randomUUID } from 'node:crypto';
import { checkNumber } from './options.js';
import { DEFAULT_STORE_TIMEOUT_MS, within } from './time.js';

export type EventClaim = 'claimed' | 'busy' | 'done';

/**
 * State of an event while several replicas may receive it. Every step must be atomic.
 */
export interface EventStore {
  /**
   * Claims `eventId` for `leaseSeconds`. `claimed`: this caller must handle it. `busy`: somebody is
   * handling it now. `done`: it was handled. `token` is new for each claim and says whose it is.
   */
  claim(eventId: string, leaseSeconds: number, token: string): Promise<EventClaim> | EventClaim;
  /** Marks it handled and remembers that for `ttlSeconds`. */
  complete(eventId: string, ttlSeconds: number): Promise<void> | void;
  /**
   * Gives the claim back after a failure, so that the next delivery is handled. Only the claim made
   * with `token`: a handler that fails after its lease ran out must not undo what another one, which
   * took over, is doing or has done.
   */
  release(eventId: string, token: string): Promise<void> | void;
}

export interface OnceOptions {
  store: EventStore;
  /** How long a finished event is remembered, in whole seconds. Default 24 hours; the edge retries for 10 minutes. */
  ttlSeconds?: number;
  /** Longest time a handler may take before another delivery may try, in whole seconds. Default 60 s. */
  leaseSeconds?: number;
  /** Longest wait for each answer of the store, in milliseconds. Default 1500; the edge waits 5 s in all. */
  storeTimeoutMs?: number;
}

/**
 * Runs `handler` once per event. The edge delivers an event again (same `event_id`, new nonce) when
 * it got no 2xx in time, even if the first delivery was handled.
 *
 * - `handled` and `duplicate`: answer 2xx.
 * - `busy`: another delivery of the same event is being handled right now. Answer 503: if that one
 *   fails, the edge must send the event once more.
 *
 * An error of the handler gives the claim back and is thrown on: answer 5xx. So is an error of the
 * store before the handler ran, or no answer from it in time.
 */
export async function handleOnce(
  eventId: string,
  handler: () => Promise<void> | void,
  options: OnceOptions,
): Promise<'handled' | 'duplicate' | 'busy'> {
  const { store } = options;
  const leaseSeconds = checkNumber('handleOnce', 'leaseSeconds', options.leaseSeconds ?? 60, { integer: true });
  const ttlSeconds = checkNumber('handleOnce', 'ttlSeconds', options.ttlSeconds ?? 86_400, { integer: true });
  const waitMs = checkNumber('handleOnce', 'storeTimeoutMs', options.storeTimeoutMs ?? DEFAULT_STORE_TIMEOUT_MS);
  const ask = <T>(call: () => Promise<T> | T): Promise<T> => within((async () => call())(), waitMs);
  const token = randomUUID();
  const claiming = (async () => store.claim(eventId, leaseSeconds, token))();
  let claim: EventClaim;
  try {
    claim = await within(claiming, waitMs);
  } catch (error) {
    // Granted after all, a claim nobody works on would hold up the next delivery until its lease ends.
    // An error does not say that it was not: a client with a time limit of its own rejects a command
    // that Redis still carries out. The token makes sure that only this claim is given back.
    const giveBack = (): Promise<void> => ask(() => store.release(eventId, token));
    claiming.then((late) => (late === 'claimed' ? giveBack() : undefined), giveBack).catch(() => {});
    throw error;
  }
  if (claim === 'done') return 'duplicate';
  if (claim === 'busy') return 'busy';
  try {
    await handler();
  } catch (error) {
    try {
      await ask(() => store.release(eventId, token));
    } catch {
      // The lease runs out by itself; the handler's error is the one that matters.
    }
    throw error;
  }
  try {
    await ask(() => store.complete(eventId, ttlSeconds));
  } catch {
    // The work is done, so the answer must be 2xx: an error here would make the edge send the
    // event again and the work would be done twice once the lease has run out.
  }
  return 'handled';
}

/** Keeps events in this process; enough for one replica, and for tests. */
export class MemoryEventStore implements EventStore {
  /** `token` is that of the claim; an event that was handled has none. */
  readonly #events = new Map<string, { token: string | undefined; expires: number }>();
  readonly #maxEntries: number;
  readonly #now: () => number;

  /** @param options.maxEntries Default 100 000; beyond it the oldest events are forgotten. */
  constructor(options: { maxEntries?: number; now?: () => number } = {}) {
    this.#maxEntries = checkNumber('MemoryEventStore', 'maxEntries', options.maxEntries ?? 100_000, { integer: true });
    this.#now = options.now ?? Date.now;
  }

  claim(eventId: string, leaseSeconds: number, token: string): EventClaim {
    const known = this.#events.get(eventId);
    if (known && known.expires > this.#now()) return known.token === undefined ? 'done' : 'busy';
    this.#put(eventId, token, leaseSeconds);
    return 'claimed';
  }

  complete(eventId: string, ttlSeconds: number): void {
    this.#put(eventId, undefined, ttlSeconds);
  }

  release(eventId: string, token: string): void {
    if (this.#events.get(eventId)?.token === token) this.#events.delete(eventId);
  }

  #put(eventId: string, token: string | undefined, seconds: number): void {
    this.#events.delete(eventId);
    this.#events.set(eventId, { token, expires: this.#now() + seconds * 1000 });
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
  eval(script: string, numberOfKeys: number, key: string, argument: string): Promise<unknown>;
}

const DONE = 'done';
/** Compare and delete in one step: between a GET and a DEL another replica could take over. */
const RELEASE = "if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('DEL', KEYS[1]) end return 0";

/** Shares events between replicas through Redis. */
export class RedisEventStore implements EventStore {
  readonly #redis: RedisEvents;
  readonly #prefix: string;

  constructor(redis: RedisEvents, options: { prefix?: string } = {}) {
    this.#redis = redis;
    this.#prefix = options.prefix ?? 'gossip:event:';
  }

  async claim(eventId: string, leaseSeconds: number, token: string): Promise<EventClaim> {
    const key = this.#prefix + eventId;
    if ((await this.#redis.set(key, `busy:${token}`, 'EX', leaseSeconds, 'NX')) === 'OK') return 'claimed';
    // Gone in between means the other delivery failed or its lease ran out: let the edge retry.
    return (await this.#redis.get(key)) === DONE ? 'done' : 'busy';
  }

  async complete(eventId: string, ttlSeconds: number): Promise<void> {
    await this.#redis.set(this.#prefix + eventId, DONE, 'EX', ttlSeconds);
  }

  async release(eventId: string, token: string): Promise<void> {
    await this.#redis.eval(RELEASE, 1, this.#prefix + eventId, `busy:${token}`);
  }
}
