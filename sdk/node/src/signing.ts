import { createHash, createHmac, timingSafeEqual } from 'node:crypto';
import type { NonceStore } from './nonce-store.js';
import { numberProblem } from './options.js';
import { DEFAULT_STORE_TIMEOUT_MS, within } from './time.js';

// api/signing.md, version 1. The checks run in the same order as in the edge's own verifier
// (internal/signing/verify.go), so both give the same reason for the same request.

const VERSION = 'v1';
const MAX_ENTRIES = 5;
const DEFAULT_TOLERANCE_S = 300;
const MAX_TOLERANCE_S = 3600;
const MIN_NONCE_TTL_S = 600;

export type VerifyFailure =
  | 'missing_header'
  | 'bad_timestamp'
  | 'timestamp_out_of_window'
  | 'consumer_mismatch'
  | 'no_v1_signature'
  | 'too_many_signatures'
  | 'signature_mismatch'
  | 'nonce_replayed'
  | 'nonce_store_unavailable';

export type VerifyResult =
  | { ok: true; consumer: string; timestamp: number }
  | {
      ok: false;
      reason: VerifyFailure;
      /**
       * What to answer. 401 tells the edge to drop the event; 503, only for
       * `nonce_store_unavailable`, makes it deliver the event again later.
       */
      httpStatus: 401 | 503;
    };

/** Node's `req.headers`, a `Headers` object, or any plain record. */
export type HeaderSource =
  | Headers
  | Record<string, string | readonly string[] | undefined>;

export interface VerifyRequestInput {
  /** `POST` for callbacks and offers, `GET` for a WebSocket upgrade. */
  method: string;
  /**
   * The exact URL string you gave the edge (configured callback URL, `callback_urls` entry,
   * `offer_url` or `stream_url`), not one rebuilt from `Host` behind a proxy.
   */
  url: string;
  headers: HeaderSource;
  /** The body as received, before any JSON parsing. Leave out for a WebSocket upgrade. */
  rawBody?: Uint8Array | string | undefined;
  /** Your consumer id. */
  consumer: string;
  /** Your callback secrets: one, or two while rotating. */
  secrets: readonly string[];
  /** Remembers nonces. All replicas that verify for one consumer must share one store. */
  nonceStore: NonceStore;
  /**
   * Longest wait for the nonce store, in milliseconds. Default 1500. The edge itself waits 5 s for the
   * answer to a callback, 3 s for a media socket and 4 s for an offer, the time of `onOffer` included.
   */
  storeTimeoutMs?: number;
  /** Accepted clock difference, 1 to 3600 s. Default 300 s. */
  toleranceS?: number;
  /** Current time in milliseconds; for tests. */
  now?: () => number;
}

/**
 * Verifies that a callback, an inbound offer or a WebSocket upgrade comes from the edge and is new.
 * It never throws for a bad request; it throws a `TypeError` for a wrong set-up (no secrets, a
 * parsed body, a tolerance that is not a number), which must not look like an attack.
 */
export async function verifyRequest(input: VerifyRequestInput): Promise<VerifyResult> {
  const { secrets, rawBody } = input;
  if (secrets.length === 0 || secrets.some((s) => typeof s !== 'string' || s === '')) {
    throw new TypeError('verifyRequest: secrets must hold at least one non-empty secret');
  }
  if (rawBody !== undefined && typeof rawBody !== 'string' && !(rawBody instanceof Uint8Array)) {
    throw new TypeError('verifyRequest: rawBody must be the bytes as received, not a parsed body');
  }
  const tolerance = input.toleranceS ?? DEFAULT_TOLERANCE_S;
  const problem = numberProblem(tolerance, { max: MAX_TOLERANCE_S });
  if (problem) throw new TypeError(`verifyRequest: toleranceS ${problem}`);
  const storeTimeoutMs = input.storeTimeoutMs ?? DEFAULT_STORE_TIMEOUT_MS;
  const timeoutProblem = numberProblem(storeTimeoutMs);
  if (timeoutProblem) throw new TypeError(`verifyRequest: storeTimeoutMs ${timeoutProblem}`);

  const consumer = single(input.headers, 'x-gossip-consumer');
  const timestamp = single(input.headers, 'x-gossip-timestamp');
  const nonce = single(input.headers, 'x-gossip-nonce');
  const signature = headerValues(input.headers, 'x-gossip-signature').join(',');
  if (!consumer || !timestamp || !nonce || !signature.trim()) return fail('missing_header');
  if (!/^[0-9a-f]{32}$/.test(nonce)) return fail('missing_header');

  if (consumer !== input.consumer) return fail('consumer_mismatch');

  if (!/^[0-9]{1,12}$/.test(timestamp)) return fail('bad_timestamp');
  const now = Math.floor((input.now ?? Date.now)() / 1000);
  // Written so that a clock that gives NaN refuses, too.
  if (!(Math.abs(now - Number(timestamp)) <= tolerance)) return fail('timestamp_out_of_window');

  const entries = signature.split(',');
  if (entries.length > MAX_ENTRIES) return fail('too_many_signatures');
  const given = entries
    .map((e) => e.trim())
    .filter((e) => e.startsWith(`${VERSION}=`))
    .map((e) => e.slice(VERSION.length + 1));
  if (given.length === 0) return fail('no_v1_signature');

  const canonical = canonicalString(input.method, input.url, timestamp, nonce, consumer, rawBody);
  let matched = false;
  for (const secret of secrets) {
    const want = hmac(secret, canonical);
    // No early exit: how long this takes must not say which pair matched.
    for (const got of given) matched = equal(want, got) || matched;
  }
  if (!matched) return fail('signature_mismatch');

  // Only a genuine request may use up room in the replay store.
  let fresh: boolean;
  try {
    const key = `${consumer}:${nonce}`;
    const add = (async () => input.nonceStore.add(key, Math.max(MIN_NONCE_TTL_S, 2 * tolerance)))();
    // A store that answers later has used the nonce up, which is fine: the edge signs every attempt
    // with a new one.
    fresh = await within(add, storeTimeoutMs);
  } catch {
    return { ok: false, reason: 'nonce_store_unavailable', httpStatus: 503 };
  }
  if (fresh !== true) return fail('nonce_replayed');
  return { ok: true, consumer, timestamp: Number(timestamp) };
}

function fail(reason: VerifyFailure): VerifyResult {
  return { ok: false, reason, httpStatus: 401 };
}

/** @internal Shared with the request builder of the testing entry point. */
export function canonicalString(
  method: string,
  url: string,
  timestamp: string,
  nonce: string,
  consumer: string,
  body: Uint8Array | string | undefined,
): string {
  const bodyHash = createHash('sha256').update(body ?? '').digest('hex');
  return [VERSION, method.toUpperCase(), url, timestamp, nonce, consumer, bodyHash].join('\n');
}

/** @internal */
export function hmac(secret: string, canonical: string): string {
  return createHmac('sha256', secret).update(canonical, 'utf8').digest('hex');
}

function equal(want: string, got: string): boolean {
  const a = Buffer.from(want);
  const b = Buffer.from(got);
  return a.length === b.length && timingSafeEqual(a, b);
}

/** One value, or `undefined` when the header is missing, empty or repeated. */
function single(headers: HeaderSource, name: string): string | undefined {
  const values = headerValues(headers, name);
  return values.length === 1 ? values[0] : undefined;
}

function headerValues(headers: HeaderSource, name: string): readonly string[] {
  if (typeof (headers as Headers).get === 'function' && !Array.isArray(headers)) {
    const value = (headers as Headers).get(name);
    return value === null ? [] : [value];
  }
  const values: string[] = [];
  for (const [key, value] of Object.entries(headers as Record<string, string | readonly string[] | undefined>)) {
    if (key.toLowerCase() !== name || value === undefined) continue;
    if (typeof value === 'string') values.push(value);
    else values.push(...value);
  }
  return values;
}
