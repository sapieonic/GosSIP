import { randomBytes } from 'node:crypto';
import { canonicalString, hmac } from '../signing.js';

export interface SignRequestInput {
  /** Default `POST`. Use `GET` for a WebSocket upgrade. */
  method?: 'POST' | 'GET';
  url: string;
  /** An object is sent as JSON, a string as it is. Leave out for a WebSocket upgrade. */
  body?: unknown;
  consumer: string;
  /** One secret, or two while rotating. */
  secrets: readonly string[];
  /** Unix seconds. Default now. */
  timestamp?: number;
  /** Default random. */
  nonce?: string;
  /** 1 for the first delivery. */
  attempt?: number;
}

export interface SignedRequest {
  method: 'POST' | 'GET';
  url: string;
  headers: Record<string, string>;
  /** Exactly the text that was signed. */
  body: string;
}

/** Builds a request signed the way the edge signs (api/signing.md), for tests of your handlers. */
export function signRequest(input: SignRequestInput): SignedRequest {
  const { url, consumer, secrets } = input;
  const method = input.method ?? 'POST';
  const body = input.body === undefined ? '' : typeof input.body === 'string' ? input.body : JSON.stringify(input.body);
  const timestamp = String(input.timestamp ?? Math.floor(Date.now() / 1000));
  const nonce = input.nonce ?? randomBytes(16).toString('hex');
  const canonical = canonicalString(method, url, timestamp, nonce, consumer, body);
  const headers: Record<string, string> = {
    'x-gossip-consumer': consumer,
    'x-gossip-timestamp': timestamp,
    'x-gossip-nonce': nonce,
    'x-gossip-signature': secrets.map((s) => `v1=${hmac(s, canonical)}`).join(','),
  };
  if (method === 'POST') {
    headers['content-type'] = 'application/json';
    headers['x-gossip-delivery-attempt'] = String(input.attempt ?? 1);
    const event = typeof input.body === 'object' && input.body !== null ? (input.body as Record<string, unknown>) : {};
    const copy = { event: 'x-gossip-event', event_id: 'x-gossip-event-id', call_id: 'x-gossip-call-id' };
    for (const [field, name] of Object.entries(copy)) {
      const value = event[field];
      if (typeof value === 'string') headers[name] = value;
    }
  }
  return { method, url, headers, body };
}
