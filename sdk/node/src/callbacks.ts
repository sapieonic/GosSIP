import type { GossipCallback } from './types.js';
import { bool, type Check, nullable, num, obj, str } from './shape.js';

/**
 * An event this version of the SDK does not know. The edge may add events within v1: answer 2xx,
 * because any 4xx makes it drop the event and count an error.
 */
export interface UnknownCallback {
  event: 'unknown';
  /** The event name as sent. */
  name: string;
  event_id: string | undefined;
  body: Record<string, unknown>;
}

export type ParsedCallback = GossipCallback | UnknownCallback;

/** The body is not a callback at all. After a valid signature this means a bug on one side. */
export class CallbackFormatError extends Error {
  constructor(problem: string) {
    super(`not a GosSIP callback: ${problem}`);
    this.name = 'CallbackFormatError';
  }
}

const envelope = { event_id: str, sequence: num, call_id: str, consumer: str, direction: str, occurred_at: str };
const leg = { from: str, to: str, trunk_id: str, sip_call_id: str };
const ending = {
  status: str,
  reason: nullable(str),
  sip_status: nullable(num),
  q850: nullable(num),
  ended_by: str,
  answered: bool,
  duration_s: num,
  ring_ms: num,
  talk_ms: num,
  timings: obj({}),
  recording_pending: bool,
};

const shapes: Record<GossipCallback['event'], Check> = {
  ringing: obj({ ...envelope, ...leg, sip_status: num }),
  answer: obj({ ...envelope, ...leg, codec: str, answered_at: str, ring_ms: num }),
  hangup: obj({ ...envelope, ...leg, ...ending }),
  recording: obj({ ...envelope, recording: obj({ status: str, bucket: str, key: str, region: str, started_at: str }) }),
  'inbound-offer': obj({ ...envelope, ...leg, did: str, offer_deadline_at: str }),
  'inbound-status': obj({ ...envelope, ...leg, ...ending, did: str, offer: obj({}) }),
  'edge-started': obj({ event_id: str, consumer: str, occurred_at: str, boot_id: str }),
};

/**
 * Parses the body of a callback whose signature was verified. An unknown event name comes back as
 * `event: 'unknown'`; only something that is not a callback throws `CallbackFormatError`.
 */
export function parseCallback(rawBody: Uint8Array | string): ParsedCallback {
  const text = typeof rawBody === 'string' ? rawBody : new TextDecoder().decode(rawBody);
  let body: unknown;
  try {
    body = JSON.parse(text);
  } catch {
    throw new CallbackFormatError('the body is not JSON');
  }
  const problem = obj({ event: str })(body, 'body');
  if (problem) throw new CallbackFormatError(problem);
  const record = body as Record<string, unknown> & { event: string };
  if (!Object.hasOwn(shapes, record.event)) {
    const id = record['event_id'];
    return { event: 'unknown', name: record.event, event_id: typeof id === 'string' ? id : undefined, body: record };
  }
  const wrong = shapes[record.event as GossipCallback['event']](record, 'body');
  if (wrong) throw new CallbackFormatError(wrong);
  return record as unknown as GossipCallback;
}
