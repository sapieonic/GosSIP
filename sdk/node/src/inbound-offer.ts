import { checkNumber } from './options.js';
import { monotonicMs } from './time.js';
import type { InboundOfferAnswer, InboundOfferCallback, InboundOfferReject, InboundOfferStream } from './types.js';

/** The edge gives the consumer 4 s from the INVITE; the answer needs some of it to travel back. */
const MAX_BUDGET_MS = 4_000;
const DEFAULT_MARGIN_MS = 500;
const REJECT_STATUSES: readonly number[] = [403, 404, 480, 486, 503, 603];
const CALLBACK_URL_KEYS = ['default', 'ringing', 'answer', 'hangup', 'recording', 'inbound-status'];

/** An answer the edge would treat as no answer. The message names the field, never its value. */
export class OfferAnswerError extends Error {
  readonly field: string;

  constructor(field: string, problem: string) {
    super(`inbound offer answer: ${field} ${problem}`);
    this.name = 'OfferAnswerError';
    this.field = field;
  }
}

/** Accept the call: the edge answers it and opens `stream_url`. */
export function streamAnswer(fields: Omit<InboundOfferStream, 'action'>): InboundOfferStream {
  const answer: InboundOfferStream = { action: 'stream', ...fields };
  checkOfferAnswer(answer);
  return answer;
}

/** Refuse the call with a final SIP status. Default 603 (Decline). */
export function rejectAnswer(sipStatus: NonNullable<InboundOfferReject['sip_status']> = 603, clientRef?: string): InboundOfferReject {
  const answer: InboundOfferReject = {
    action: 'reject',
    sip_status: sipStatus,
    ...(clientRef === undefined ? {} : { client_ref: clientRef }),
  };
  checkOfferAnswer(answer);
  return answer;
}

/**
 * Checks an answer against `api/schemas/inbound-offer-response.json`. The edge is strict: one
 * unknown or malformed field and the caller hears the fallback clip. Whether the URLs are inside
 * your allowed prefixes is known only to the edge.
 */
export function checkOfferAnswer(answer: InboundOfferAnswer): void {
  const fields = answer as unknown as Record<string, unknown>;
  const allowed =
    answer.action === 'stream'
      ? ['action', 'stream_url', 'stream_params', 'max_duration_s', 'record', 'client_ref', 'callback_urls']
      : ['action', 'sip_status', 'client_ref'];
  if (answer.action !== 'stream' && answer.action !== 'reject') {
    throw new OfferAnswerError('action', 'must be stream or reject');
  }
  for (const [name, value] of Object.entries(fields)) {
    // JSON.stringify leaves undefined out, so it is the same as absent.
    if (value !== undefined && !allowed.includes(name)) throw new OfferAnswerError(name, 'is not a field of this answer');
  }
  const ref = fields['client_ref'];
  if (ref !== undefined && ref !== null && (typeof ref !== 'string' || [...ref].length > 128)) {
    throw new OfferAnswerError('client_ref', 'must be a string of at most 128 characters');
  }
  if (answer.action === 'reject') {
    if (answer.sip_status !== undefined && !REJECT_STATUSES.includes(answer.sip_status)) {
      throw new OfferAnswerError('sip_status', `must be one of ${REJECT_STATUSES.join(', ')}`);
    }
    return;
  }
  checkUrl('stream_url', answer.stream_url, ['ws:', 'wss:']);
  if (answer.record !== undefined && typeof answer.record !== 'boolean') {
    throw new OfferAnswerError('record', 'must be a boolean');
  }
  const max = answer.max_duration_s;
  if (max !== undefined && (!Number.isInteger(max) || max < 10 || max > 14_400)) {
    throw new OfferAnswerError('max_duration_s', 'must be a whole number from 10 to 14400');
  }
  if (answer.stream_params !== undefined) {
    const params = Object.entries(answer.stream_params);
    if (params.length > 32) throw new OfferAnswerError('stream_params', 'must have at most 32 entries');
    for (const [name, value] of params) {
      if (!/^[A-Za-z0-9_.-]{1,64}$/.test(name)) throw new OfferAnswerError('stream_params', 'has a name that is not allowed');
      if (typeof value !== 'string' || [...value].length > 1024) {
        throw new OfferAnswerError(`stream_params.${name}`, 'must be a string of at most 1024 characters');
      }
    }
  }
  if (answer.callback_urls !== undefined) {
    for (const [name, value] of Object.entries(answer.callback_urls)) {
      if (value === undefined) continue;
      if (!CALLBACK_URL_KEYS.includes(name)) throw new OfferAnswerError('callback_urls', 'has an unknown event');
      checkUrl(`callback_urls.${name}`, value, ['http:', 'https:']);
    }
  }
}

function checkUrl(field: string, value: unknown, protocols: string[]): void {
  let protocol: string | undefined;
  try {
    protocol = typeof value === 'string' && value.length <= 2048 ? new URL(value).protocol : undefined;
  } catch {
    // Reported below.
  }
  // The scheme is compared with the text as well: the edge's pattern is case-sensitive.
  if (!protocol || !protocols.includes(protocol) || !(value as string).startsWith(`${protocol}//`)) {
    throw new OfferAnswerError(field, `must be a ${protocols.map((p) => `${p}//`).join(' or ')} URL of at most 2048 characters`);
  }
}

export interface AnswerOfferOptions {
  /** Kept back from the edge's deadline for the way back. Default 500 ms. */
  marginMs?: number;
  /**
   * `performance.now()` when the request arrived. Give it when you did something before this call,
   * such as reading the body and asking a nonce store: that time is part of the edge's limit.
   * Default: now.
   */
  receivedAtMs?: number;
}

export interface OfferResponse {
  /** What to answer: 200 with `body`, or 503 without one. */
  status: 200 | 503;
  body: InboundOfferAnswer | undefined;
  result: 'answered' | 'timeout' | 'failed';
  /** For `failed`: what `decide` threw, or why its answer is not valid. */
  error?: unknown;
}

/**
 * Lets `decide` choose what happens to an inbound call, within the time the edge gives. If it is
 * too slow, throws or returns something the edge would not accept, the result is a 503: the edge
 * then plays the number's fallback clip or sends 480, which is better than an answer that comes
 * too late. `signal` aborts at that moment, so `decide` can undo what it had prepared.
 *
 * The budget is counted from `receivedAtMs` with the length the edge put in the offer
 * (`offer_deadline_at - occurred_at`), not against the wall clock, so a clock difference between
 * the two machines does not eat it.
 */
export async function answerInboundOffer(
  offer: InboundOfferCallback,
  decide: (offer: InboundOfferCallback, signal: AbortSignal) => Promise<InboundOfferAnswer> | InboundOfferAnswer,
  options: AnswerOfferOptions = {},
): Promise<OfferResponse> {
  const marginMs = checkNumber('answerInboundOffer', 'marginMs', options.marginMs ?? DEFAULT_MARGIN_MS, { min: 0, max: MAX_BUDGET_MS });
  const length = Date.parse(offer.offer_deadline_at) - Date.parse(offer.occurred_at);
  const total = Number.isFinite(length) && length > 0 ? Math.min(length, MAX_BUDGET_MS) : MAX_BUDGET_MS;
  const now = monotonicMs();
  const receivedAt = checkNumber('answerInboundOffer', 'receivedAtMs', options.receivedAtMs ?? now, { min: 0, max: now });
  const budget = Math.max(0, total - marginMs - (now - receivedAt));

  const controller = new AbortController();
  let timer: NodeJS.Timeout | undefined;
  const timeout = new Promise<'timeout'>((resolve) => {
    timer = setTimeout(() => resolve('timeout'), budget);
  });
  try {
    const decision = (async () => decide(offer, controller.signal))();
    const answer = await Promise.race([decision, timeout]);
    if (answer === 'timeout') {
      controller.abort();
      return { status: 503, body: undefined, result: 'timeout' };
    }
    checkOfferAnswer(answer);
    return { status: 200, body: answer, result: 'answered' };
  } catch (error) {
    controller.abort();
    return { status: 503, body: undefined, result: 'failed', error };
  } finally {
    clearTimeout(timer);
  }
}
