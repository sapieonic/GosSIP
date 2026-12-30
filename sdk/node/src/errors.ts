import { redactJson, redactText } from './redact.js';
import type { ErrorCode } from './types.js';

/**
 * What a failed request did on the edge:
 *
 * - `refused`: the edge answered and did not do it. For a dial, only an answer with the edge's own
 *   boot id counts as one: a proxy that says 403 or 504 does not know what the edge did.
 * - `not_sent`: the request never reached the edge.
 * - `unknown`: it was sent, or may have been, and nothing says what became of it. A dial with this
 *   outcome may be ringing a phone right now.
 */
export type RequestOutcome = 'refused' | 'not_sent' | 'unknown';

export interface GossipErrorFields {
  code: string;
  operation: string;
  outcome: RequestOutcome;
  retryable: boolean;
  retryAfterMs?: number | undefined;
  callbacksWillFollow?: boolean | 'unknown' | undefined;
  callId?: string | undefined;
  bootId?: string | undefined;
  requestId?: string | undefined;
  traceId?: string | undefined;
}

const brand = Symbol.for('@magick-comms/gossip-sdk/error');

/**
 * Base class of everything the SDK throws on purpose. It never holds a token, a password, a URL
 * or a full phone number, so it can be logged as it is; for the same reason the original error of
 * the HTTP client is not kept as `cause`, only its code.
 */
export class GossipError extends Error {
  /** Short stable code: an error code of the contract, or one of the SDK's own (see subclasses). */
  readonly code: string;
  /** The operation that failed, for example `putTrunk`. Never the path: it can hold a number. */
  readonly operation: string;
  readonly outcome: RequestOutcome;
  /** The same operation may succeed later without anybody changing anything. */
  readonly retryable: boolean;
  /** How long the edge asked to wait before a retry. */
  readonly retryAfterMs: number | undefined;
  /**
   * For a failed dial: whether callbacks for this call can still arrive. `unknown` is truthy on
   * purpose, so `if (error.callbacksWillFollow)` keeps the call open in doubt. Always `false` for
   * other operations.
   */
  readonly callbacksWillFollow: boolean | 'unknown';
  /** Boot id of the edge process that answered, when one did. */
  readonly bootId: string | undefined;
  /**
   * For a failed dial: the call the edge made for it, when its answer says so. With outcome `unknown`
   * the call may be ringing; its `hangup` follows, and `calls.get` and `calls.hangup` work with it.
   */
  readonly callId: string | undefined;
  /**
   * For a dial with outcome `unknown`: the edge process that has the Idempotency-Key, if it got the
   * request. Give it to `calls.create` as `expectedBootId`, with the same key, to ask again later
   * what became of the dial. `undefined` when asking again could place a second call.
   */
  readonly bootIdBeforeDial: string | undefined;
  readonly requestId: string | undefined;
  readonly traceId: string | undefined;

  constructor(message: string, fields: GossipErrorFields) {
    super(redactText(message));
    this.name = new.target.name;
    this.code = fields.code;
    this.operation = fields.operation;
    this.outcome = fields.outcome;
    this.retryable = fields.retryable;
    this.retryAfterMs = fields.retryAfterMs;
    this.callbacksWillFollow = fields.callbacksWillFollow ?? false;
    this.callId = fields.callId;
    this.bootId = fields.bootId;
    this.bootIdBeforeDial = undefined;
    this.requestId = fields.requestId;
    this.traceId = fields.traceId;
    Object.defineProperty(this, brand, { value: true });
  }

  toJSON(): Record<string, unknown> {
    return { ...(this as unknown as Record<string, unknown>), message: this.message };
  }
}

/** @internal */
export function setBootIdBeforeDial(error: GossipError, bootId: string | undefined): void {
  (error as { bootIdBeforeDial: string | undefined }).bootIdBeforeDial = bootId;
}

/**
 * True for any error of this SDK, also when the ESM and the CommonJS build are both loaded in one
 * process, where `instanceof` against the other copy's class says no.
 */
export function isGossipError(error: unknown): error is GossipError {
  return typeof error === 'object' && error !== null && brand in error;
}

export interface GossipApiErrorFields {
  status: number;
  code: string;
  message: string;
  sipStatus: number | null;
  retryAfterMs: number | undefined;
  details: Record<string, unknown>;
  operation: string;
  bootId?: string | undefined;
  requestId?: string | undefined;
  traceId?: string | undefined;
}

/** The edge answered with an error of the contract (`api/schemas/error.json`). */
export class GossipApiError extends GossipError {
  /** `(string & {})`: the edge may add codes within v1. */
  declare readonly code: ErrorCode | (string & {});
  readonly status: number;
  /** Final SIP status when the trunk refused the call. */
  readonly sipStatus: number | null;
  /** `error.details` of the contract, with URLs and phone numbers masked. */
  readonly details: Readonly<Record<string, unknown>>;
  /**
   * For a dial: the edge stored this answer under the Idempotency-Key and would only repeat it, so
   * a later attempt needs a new key.
   */
  readonly newKeyRequired: boolean;

  constructor(fields: GossipApiErrorFields) {
    const { status, code, details } = fields;
    const dial = fields.operation === 'createCall';
    const reason = details['reason'];
    const unknown =
      code === 'internal_error' ||
      // The key belongs to an earlier dial, which may be ringing. Only the refusal of a dial that was
      // meant for another process says that nothing happened.
      (dial && code === 'idempotency_conflict' && reason !== 'boot_id_mismatch') ||
      // Every answer of the edge carries its boot id. Without one, something in between answered.
      (dial && fields.bootId === undefined);
    super(`${fields.operation}: ${status} ${code}: ${fields.message}`, {
      code,
      operation: fields.operation,
      outcome: unknown ? 'unknown' : 'refused',
      // Blindly repeating a dial that may have gone out can ring the same phone twice.
      retryable: !(dial && unknown) && isRetryable(status, code, details),
      retryAfterMs: fields.retryAfterMs,
      callbacksWillFollow: dial && unknown ? 'unknown' : false,
      callId: dial && typeof details['call_id'] === 'string' ? details['call_id'] : undefined,
      bootId: fields.bootId,
      requestId: fields.requestId,
      traceId: fields.traceId,
    });
    this.status = status;
    this.sipStatus = fields.sipStatus;
    this.details = redactJson(details) as Record<string, unknown>;
    this.newKeyRequired =
      dial &&
      !unknown &&
      (code === 'auth_rejected' ||
        code === 'refused' ||
        code === 'not_sent' ||
        (code === 'rate_limited' && details['reason'] !== 'auth_failures'));
  }
}

function isRetryable(status: number, code: string, details: Record<string, unknown>): boolean {
  switch (code as ErrorCode) {
    case 'quota_exceeded':
    case 'rate_limited':
    case 'trunk_down':
    case 'capacity_exceeded':
    case 'draining':
    case 'not_sent':
    case 'internal_error':
      return true;
    case 'idempotency_conflict':
      return details['reason'] === 'in_progress';
    case 'conflict':
      // A recording that is still uploading, or a trunk whose numbers are about to move.
      return typeof details['did_count'] === 'number' || isPendingRecording(details['recording_status']);
    case 'invalid_trunk_host':
      // The name server did not answer. A name that does not exist, or that points to a private
      // address, needs a person.
      return details['problem'] === 'unresolvable';
    case 'invalid_request':
    case 'unauthorized':
    case 'destination_not_allowed':
    case 'not_found':
    case 'did_owned_by_other_consumer':
    case 'url_not_allowed':
    case 'not_implemented':
    case 'auth_rejected':
    case 'refused':
      return false;
    default:
      // A code this version does not know is treated like its status class (error.json).
      return status === 408 || status === 429 || status >= 500;
  }
}

function isPendingRecording(status: unknown): boolean {
  return typeof status === 'string' && status !== 'failed';
}

export type ConnectionErrorCode = 'timeout' | 'aborted' | 'connect_failed' | 'connection_lost';

/** No answer from the edge. `outcome` says whether the request can have reached it. */
export class GossipConnectionError extends GossipError {
  declare readonly code: ConnectionErrorCode;
  /** Code of the underlying system error, for example `ECONNREFUSED`. */
  readonly systemCode: string | undefined;

  constructor(
    code: ConnectionErrorCode,
    operation: string,
    outcome: 'not_sent' | 'unknown',
    systemCode?: string,
  ) {
    const dialMayBeUp = operation === 'createCall' && outcome === 'unknown';
    super(`${operation}: ${code}${systemCode ? ` (${systemCode})` : ''}; outcome ${outcome}`, {
      code,
      operation,
      outcome,
      // Repeating a dial that may have gone out can ring the same phone twice.
      retryable: !dialMayBeUp && code !== 'aborted',
      callbacksWillFollow: dialMayBeUp ? 'unknown' : false,
    });
    this.systemCode = systemCode;
  }
}

/**
 * Something answered, but not as the contract says: a proxy's error page, a redirect, a body cut
 * short. The body is not kept, because nobody knows what is in it.
 */
export class GossipResponseError extends GossipError {
  declare readonly code: 'unexpected_redirect' | 'malformed_response';
  readonly status: number;

  constructor(
    code: 'unexpected_redirect' | 'malformed_response',
    operation: string,
    status: number,
    problem: string,
    context: { bootId?: string | undefined; requestId?: string | undefined; traceId?: string | undefined },
  ) {
    const dialMayBeUp = operation === 'createCall' && (code === 'malformed_response' || context.bootId === undefined);
    super(`${operation}: ${code} (HTTP ${status}): ${problem}`, {
      code,
      operation,
      outcome: code === 'unexpected_redirect' && !dialMayBeUp ? 'refused' : 'unknown',
      retryable: !dialMayBeUp && (status >= 500 || status === 429 || status === 408 || (status >= 200 && status < 300)),
      callbacksWillFollow: dialMayBeUp ? 'unknown' : false,
      ...context,
    });
    this.status = status;
  }
}

/**
 * `calls.create` with `expectedBootId` could not find out what became of the earlier dial, and has
 * not placed a call that it knows of. The outcome of the earlier dial stays `unknown`.
 *
 * - `boot_changed`: another edge process runs now. The call, if there was one, has ended with the old
 *   process, and the key is forgotten. Nothing was sent. A new attempt needs a new key.
 * - `unanswered`: no answer about the call; `reason` has the code of the last error. You may ask
 *   again if `bootIdBeforeDial` is set.
 */
export class GossipRepeatError extends GossipError {
  declare readonly code: 'boot_changed' | 'unanswered';
  readonly reason: string | undefined;

  constructor(code: 'boot_changed' | 'unanswered', reason?: string, bootId?: string) {
    super(`createCall: ${code}${reason ? ` (${reason})` : ''}; nobody knows what became of the first dial`, {
      code,
      operation: 'createCall',
      outcome: 'unknown',
      retryable: false,
      callbacksWillFollow: 'unknown',
      bootId,
    });
    this.reason = reason;
  }
}

/** The SDK refused the arguments before sending anything. The value itself is not in the message. */
export class GossipInputError extends GossipError {
  declare readonly code: 'invalid_input';
  readonly field: string;

  constructor(operation: string, field: string, problem: string) {
    super(`${operation}: ${field} ${problem}`, {
      code: 'invalid_input',
      operation,
      outcome: 'not_sent',
      retryable: false,
    });
    this.field = field;
  }
}
