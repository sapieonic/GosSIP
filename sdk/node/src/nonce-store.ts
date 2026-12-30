import { checkNumber } from './options.js';

/**
 * Remembers keys for a while. `verifyRequest` uses it against replays. Checking and storing must be
 * one atomic step, and a store that cannot answer must reject, never guess: the request is then
 * refused with 503 and the edge sends a callback again.
 */
export interface NonceStore {
  /** Stores `key` for `ttlSeconds`. Resolves `true` when it was new, `false` when already there. */
  add(key: string, ttlSeconds: number): boolean | Promise<boolean>;
}

/**
 * Keeps nonces in this process. Only right when one process verifies for the consumer: with several
 * replicas a captured request could be replayed to another one (api/signing.md §5).
 */
export class MemoryNonceStore implements NonceStore {
  readonly #expiry = new Map<string, number>();
  readonly #maxEntries: number;
  readonly #now: () => number;

  /** @param options.maxEntries Default 100 000. A full store rejects instead of forgetting a live nonce. */
  constructor(options: { maxEntries?: number; now?: () => number } = {}) {
    this.#maxEntries = checkNumber('MemoryNonceStore', 'maxEntries', options.maxEntries ?? 100_000, { integer: true });
    this.#now = options.now ?? Date.now;
  }

  get size(): number {
    return this.#expiry.size;
  }

  add(key: string, ttlSeconds: number): boolean {
    const now = this.#now();
    const known = this.#expiry.get(key);
    if (known !== undefined && known > now) return false;
    this.#expiry.delete(key);
    // Insertion order is expiry order while the lifetime is the same for every key, which it is
    // within one verifier, so expired entries are at the front.
    for (const [k, expires] of this.#expiry) {
      if (expires > now) break;
      this.#expiry.delete(k);
    }
    if (this.#expiry.size >= this.#maxEntries) throw new Error('nonce store is full');
    this.#expiry.set(key, now + ttlSeconds * 1000);
    return true;
  }
}

/** The one Redis command the store needs; `ioredis` clients fit as they are. */
export interface RedisSetNx {
  set(key: string, value: string, ex: 'EX', seconds: number, nx: 'NX'): Promise<unknown>;
}

/** Shares nonces between replicas through Redis. */
export class RedisNonceStore implements NonceStore {
  readonly #redis: RedisSetNx;
  readonly #prefix: string;

  constructor(redis: RedisSetNx, options: { prefix?: string } = {}) {
    this.#redis = redis;
    this.#prefix = options.prefix ?? 'gossip:nonce:';
  }

  async add(key: string, ttlSeconds: number): Promise<boolean> {
    const reply = await this.#redis.set(this.#prefix + key, '1', 'EX', ttlSeconds, 'NX');
    if (reply === 'OK') return true;
    if (reply === null) return false;
    throw new Error('unexpected reply from Redis');
  }
}
