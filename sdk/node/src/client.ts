import { randomUUID } from 'node:crypto';
import {
  GossipApiError,
  GossipConnectionError,
  GossipError,
  GossipInputError,
  GossipRepeatError,
  GossipResponseError,
  setBootIdBeforeDial,
} from './errors.js';
import { BOOT_ID, CALL_ID, E164, IDEMPOTENCY_KEY, TRUNK_ID } from './ids.js';
import { guarded, type Logger } from './logger.js';
import { numberProblem, type NumberRange } from './options.js';
import {
  callShape,
  type Check,
  didShape,
  errorShape,
  healthShape,
  pageShape,
  recordingShape,
  trunkCheckShape,
  trunkShape,
} from './shape.js';
import { monotonicMs, sleep } from './time.js';
import type {
  Call,
  CallCreateRequest,
  CallRecording,
  Did,
  DidConfig,
  Health,
  Trunk,
  TrunkCheckResult,
  TrunkConfig,
} from './types.js';
import { SDK_VERSION } from './version.js';

export interface GossipClientOptions {
  /** Private address of the control API, for example `http://10.0.1.20:8080`. */
  baseUrl: string;
  /** Control token, or a function that returns the current one (called for every request). */
  token: string | (() => string | Promise<string>);
  /** Per request, including the body. Default 10 000 ms; the edge itself may use 5 s on a PUT or check. */
  timeoutMs?: number;
  /** For a dial. Default 10 000 ms: the edge answers within about 5 s. */
  dialTimeoutMs?: number;
  /** Replaces the built-in `fetch`. */
  fetch?: typeof fetch;
  logger?: Logger;
  /** Returns the current `traceparent` (and `tracestate`) to put on a request; other names are ignored. */
  traceHeaders?: () => Record<string, string | undefined> | undefined;
  /** The edge restarted: its trunks, numbers, calls and idempotency keys are gone. */
  onBootIdChange?: (oldBootId: string, newBootId: string) => void;
  /** After every request, for metrics. */
  onRequest?: (info: RequestInfo) => void;
}

export interface RequestInfo {
  operation: Operation;
  /** Absent when nothing answered. */
  status: number | undefined;
  /** `ok`, or the code of the error. */
  result: string;
  durationMs: number;
  bootId: string | undefined;
  requestId: string | undefined;
  traceId: string | undefined;
}

export type Operation =
  | 'createCall'
  | 'getCall'
  | 'hangUpCall'
  | 'startRecording'
  | 'getRecording'
  | 'listTrunks'
  | 'getTrunk'
  | 'putTrunk'
  | 'deleteTrunk'
  | 'checkTrunk'
  | 'listDids'
  | 'getDid'
  | 'putDid'
  | 'deleteDid'
  | 'getHealth';

export interface RequestOptions {
  signal?: AbortSignal | undefined;
  timeoutMs?: number | undefined;
}

export interface CreateCallOptions extends RequestOptions {
  /**
   * Your id for this dial attempt, 1 to 255 printable ASCII characters. Use a new one for every new
   * attempt. Without one the SDK makes a random key, which protects its own retries but not a retry
   * made by the application.
   */
  idempotencyKey?: string;
  /**
   * When the answer to the dial is lost, ask again with the same key, but only while the edge is
   * still the same process (default `true`).
   */
  recover?: boolean;
  /**
   * Asks what became of an earlier dial instead of placing a new one: give the `idempotencyKey` and
   * the same request again, with `error.bootIdBeforeDial` of the failed attempt here. The edge is asked
   * for its boot id first, and if that is another one, nothing is sent and
   * {@link GossipRepeatError} is thrown.
   *
   * With an edge that knows `X-Gossip-Expected-Boot-Id`, that holds even if it restarts in between.
   *
   * Never take `client.bootId` for this: it is only what the last answer said, and an edge that
   * restarted since then dials again. The edge keeps a key for 24 hours.
   */
  expectedBootId?: string;
  /** Longest time spent on asking again. Default 15 000 ms. */
  recoverMs?: number;
}

export interface CreateCallResult {
  call: Call;
  idempotencyKey: string;
  /** The edge had already placed this call for the same key; this is its stored answer. */
  replayed: boolean;
  /** Keep it with the call: when the edge's boot id changes, the call is over. */
  bootId: string | undefined;
}

export interface ListOptions extends RequestOptions {
  /** 1 to 500, default 100. */
  limit?: number;
  cursor?: string;
}

export interface Page<T> {
  items: T[];
  next_cursor: string | null;
}

export interface PutResult<T> {
  value: T;
  created: boolean;
  bootId: string | undefined;
}

/** What {@link GossipClient.observe} reports. */
export interface ClientObserver {
  onBootId?: (bootId: string) => void;
  /** A dial was refused because the edge does not have the trunk. */
  onUnknownTrunk?: (trunkId: string) => void;
}

interface Answer<T> {
  body: T;
  status: number;
  headers: Headers;
  bootId: string | undefined;
}

interface RequestSpec {
  operation: Operation;
  method: 'GET' | 'POST' | 'PUT' | 'DELETE';
  path: string;
  body?: unknown;
  headers?: Record<string, string>;
  /** Absent: the answer has no body worth reading (204). */
  shape?: Check;
  /** 302 is the answer of GET recording, and an error everywhere else. */
  redirectExpected?: boolean;
}

const DEFAULT_TIMEOUT_MS = 10_000;
const DEFAULT_RECOVER_MS = 15_000;
const LIST_PAGE = 500;
/** More pages than any edge has: 5 million items. */
const MAX_PAGES = 10_000;
/** The largest real answer, a full page of trunks with their longest lists, is a few MB. */
const MAX_BODY_BYTES = 32 * 1024 * 1024;

/** Client of the GosSIP control API. One instance per edge and token; safe to share. */
export class GossipClient {
  readonly calls: CallsApi;
  readonly trunks: TrunksApi;
  readonly dids: DidsApi;

  // Private fields, so that printing or serialising the client shows neither token nor address.
  readonly #baseUrl: string;
  readonly #options: GossipClientOptions;
  readonly #logger: Logger;
  readonly #boot = new BootTracker();
  readonly #observers = new Set<ClientObserver>();

  constructor(options: GossipClientOptions) {
    this.#baseUrl = checkBaseUrl(options.baseUrl);
    if (typeof options.token !== 'function' && !isToken(options.token)) {
      throw new GossipInputError('GossipClient', 'token', 'is empty or has characters a header cannot carry');
    }
    checkOption('GossipClient', 'timeoutMs', options.timeoutMs);
    checkOption('GossipClient', 'dialTimeoutMs', options.dialTimeoutMs);
    this.#options = options;
    this.#logger = guarded(options.logger);
    const send: Send = (spec, opts) => this.#send(spec, opts);
    this.calls = new CallsApi(send, {
      dialTimeoutMs: options.dialTimeoutMs ?? DEFAULT_TIMEOUT_MS,
      bootId: () => this.bootId,
      health: (opts) => this.health(opts),
      logger: this.#logger,
      unknownTrunk: (id) => this.#notify((o) => o.onUnknownTrunk?.(id)),
    });
    this.trunks = new TrunksApi(send);
    this.dids = new DidsApi(send);
  }

  /** Boot id of the edge process that answered last; `undefined` before the first answer. */
  get bootId(): string | undefined {
    return this.#boot.current;
  }

  /** `GET /v1/health` with the token, so it also lists this consumer's trunks and their state. */
  async health(options: RequestOptions = {}): Promise<Health> {
    const answer = await this.#send<Health>(
      { operation: 'getHealth', method: 'GET', path: '/v1/health', shape: healthShape },
      options,
    );
    return answer.body;
  }

  /** Listens to what the answers of this client reveal about the edge. Returns the unsubscribe function. */
  observe(observer: ClientObserver): () => void {
    this.#observers.add(observer);
    return () => this.#observers.delete(observer);
  }

  #notify(call: (observer: ClientObserver) => unknown): void {
    for (const observer of this.#observers) this.#guard(() => call(observer));
  }

  /** Runs application code that must not break a request. */
  #guard(hook: () => unknown): void {
    const failed = (error: unknown) => this.#logger.error({ error: errorName(error) }, 'gossip: a hook failed');
    try {
      const result = hook();
      if (result instanceof Promise) result.catch(failed);
    } catch (error) {
      failed(error);
    }
  }

  #sawBootId(bootId: string | undefined, startedAt: number): void {
    const previous = this.#boot.current;
    if (!bootId || !this.#boot.see(bootId, startedAt)) return;
    if (previous) {
      this.#logger.warn({ old_boot_id: previous, boot_id: bootId }, 'gossip: the edge has restarted');
      this.#guard(() => this.#options.onBootIdChange?.(previous, bootId));
    }
    this.#notify((o) => o.onBootId?.(bootId));
  }

  async #send<T>(spec: RequestSpec, options: SendOptions): Promise<Answer<T>> {
    const started = monotonicMs();
    const seen: { response?: Response; bootId?: string } = {};
    let result = 'ok';
    try {
      return await this.#exchange<T>(spec, options, seen);
    } catch (error) {
      result = error instanceof GossipError ? error.code : 'error';
      throw error;
    } finally {
      const info: RequestInfo = {
        operation: spec.operation,
        status: seen.response?.status,
        result,
        durationMs: Math.round(monotonicMs() - started),
        bootId: seen.bootId,
        requestId: header(seen.response, 'x-request-id'),
        traceId: header(seen.response, 'x-gossip-trace-id'),
      };
      this.#logger.debug({ ...info }, 'gossip: request');
      this.#guard(() => this.#options.onRequest?.(info));
    }
  }

  async #exchange<T>(
    spec: RequestSpec,
    options: SendOptions,
    seen: { response?: Response; bootId?: string },
  ): Promise<Answer<T>> {
    const { operation } = spec;
    checkOption(operation, 'timeoutMs', options.timeoutMs);
    const external = options.signal;
    if (external?.aborted) throw new GossipConnectionError('aborted', operation, 'not_sent');

    const controller = new AbortController();
    let timedOut = false;
    const timer = setTimeout(() => {
      timedOut = true;
      controller.abort();
    }, options.timeoutMs ?? this.#options.timeoutMs ?? DEFAULT_TIMEOUT_MS);
    timer.unref?.();
    const forward = () => controller.abort();
    external?.addEventListener('abort', forward, { once: true });

    const stopped = (outcome: 'not_sent' | 'unknown' = 'unknown'): GossipConnectionError | undefined => {
      if (timedOut) return new GossipConnectionError('timeout', operation, outcome);
      if (external?.aborted) return new GossipConnectionError('aborted', operation, outcome);
      return undefined;
    };

    try {
      const body = spec.body === undefined ? undefined : toJson(operation, spec.body);
      // Raced with the time-out: a token function can hang like any other request.
      const headers = await untilAborted(this.#headers(spec), controller.signal).catch((error: unknown) => {
        throw stopped('not_sent') ?? error;
      });
      if (controller.signal.aborted) throw stopped('not_sent');
      const startedAt = this.#boot.tick();
      const doFetch = this.#options.fetch ?? fetch;
      let response: Response;
      try {
        response = await untilAborted(
          doFetch(this.#baseUrl + spec.path, {
            method: spec.method,
            headers,
            // A redirect would carry the token to wherever it points.
            redirect: 'manual',
            signal: controller.signal,
            ...(body === undefined ? {} : { body }),
          }),
          controller.signal,
        );
      } catch (error) {
        const system = systemError(error);
        throw (
          stopped() ??
          new GossipConnectionError(
            system.neverConnected ? 'connect_failed' : 'connection_lost',
            operation,
            system.neverConnected ? 'not_sent' : 'unknown',
            system.code,
          )
        );
      }
      seen.response = response;
      const rawBootId = header(response, 'x-gossip-boot-id');
      const bootId = rawBootId && BOOT_ID.test(rawBootId) ? rawBootId : undefined;
      if (bootId) seen.bootId = bootId;
      this.#sawBootId(bootId, startedAt);

      const { status } = response;
      const context = {
        bootId,
        requestId: header(response, 'x-request-id'),
        traceId: header(response, 'x-gossip-trace-id'),
      };
      const malformed = (problem: string) =>
        new GossipResponseError('malformed_response', operation, status, problem, context);

      if (status >= 300 && status < 400) {
        discard(response);
        if (spec.redirectExpected && status === 302) {
          return { body: undefined as T, status, headers: response.headers, bootId };
        }
        throw new GossipResponseError('unexpected_redirect', operation, status, 'redirects are not followed', context);
      }

      let text: string | undefined;
      try {
        text = await untilAborted(readText(response), controller.signal);
      } catch {
        throw stopped() ?? new GossipConnectionError('connection_lost', operation, 'unknown');
      }

      if (text === undefined) throw malformed('the body is too large');
      if (status < 200 || status >= 300) {
        const error = parseJson(text);
        const problem = errorShape(error, 'body');
        if (problem) throw malformed(problem);
        throw apiError(operation, response, (error as { error: WireError }).error, context);
      }
      if (!spec.shape) return { body: undefined as T, status, headers: response.headers, bootId };
      const parsed = parseJson(text);
      const problem = spec.shape(parsed, 'body');
      if (problem) throw malformed(problem);
      return { body: parsed as T, status, headers: response.headers, bootId };
    } finally {
      clearTimeout(timer);
      external?.removeEventListener('abort', forward);
    }
  }

  async #headers(spec: RequestSpec): Promise<Record<string, string>> {
    const { token, traceHeaders } = this.#options;
    let value: string;
    try {
      value = typeof token === 'function' ? await token() : token;
    } catch {
      throw new GossipInputError(spec.operation, 'token', 'could not be read');
    }
    if (!isToken(value)) {
      throw new GossipInputError(spec.operation, 'token', 'is empty or has characters a header cannot carry');
    }
    const headers: Record<string, string> = {
      ...spec.headers,
      authorization: `Bearer ${value}`,
      accept: 'application/json',
      'user-agent': `gossip-sdk-node/${SDK_VERSION}`,
    };
    if (spec.body !== undefined) headers['content-type'] = 'application/json';
    this.#guard(() => {
      const trace = traceHeaders?.();
      for (const [name, v] of Object.entries(trace ?? {})) {
        const lower = name.toLowerCase();
        if (v && (lower === 'traceparent' || lower === 'tracestate')) headers[lower] = v;
      }
    });
    return headers;
  }
}

type SendOptions = RequestOptions;
type Send = <T>(spec: RequestSpec, options: SendOptions) => Promise<Answer<T>>;

interface DialDeps {
  dialTimeoutMs: number;
  bootId: () => string | undefined;
  health: (options: RequestOptions) => Promise<Health>;
  logger: Logger;
  unknownTrunk: (trunkId: string) => void;
}

export class CallsApi {
  readonly #send: Send;
  readonly #deps: DialDeps;

  /** @internal */
  constructor(send: Send, deps: DialDeps) {
    this.#send = send;
    this.#deps = deps;
  }

  /**
   * Dials. Resolves once the trunk has given its first sign of life; callbacks follow, ending with
   * exactly one `hangup`. A rejection means there is no call and no callback will come, except when
   * the error's `outcome` is `unknown`.
   *
   * A lost answer (time-out, connection cut, a proxy's error page) is asked for again with the same
   * Idempotency-Key, as long as `GET /v1/health` shows the same boot id as before the dial. A
   * restarted edge has forgotten the key and would dial a second time, so then the error is thrown
   * instead. The repeat also names that boot id in `X-Gossip-Expected-Boot-Id`, and an edge that
   * restarted after the check refuses it. Only an edge from before that header would dial again there.
   * The first request goes without the header: no process has dialled for its key yet, so a restarted
   * edge may, and with the header the first dial after every restart would be refused for nothing.
   */
  async create(request: CallCreateRequest, options: CreateCallOptions = {}): Promise<CreateCallResult> {
    const key = options.idempotencyKey ?? randomUUID();
    if (!IDEMPOTENCY_KEY.test(key)) {
      throw new GossipInputError('createCall', 'idempotencyKey', 'must be 1 to 255 printable ASCII characters without spaces');
    }
    checkOption('createCall', 'recoverMs', options.recoverMs);
    if (options.expectedBootId !== undefined) {
      return this.#repeat(request, key, { ...options, expectedBootId: options.expectedBootId });
    }
    const bootBefore = this.#deps.bootId();
    try {
      return await this.#dial(request, key, options);
    } catch (error) {
      if (!(error instanceof GossipError) || error.outcome !== 'unknown') throw error;
      if (hasKey(error)) setBootIdBeforeDial(error, error.bootId);
      // Only a missing or unreadable answer is worth asking for. An older edge drops the key after a
      // 500, although the INVITE may be out: asking again would be a second call.
      if (!isLost(error) || bootBefore === undefined) throw error;
      setBootIdBeforeDial(error, bootBefore);
      if (options.recover === false || options.signal?.aborted) throw error;
      const answer = await this.#askAgain(request, key, options, bootBefore);
      if ('call' in answer) return answer;
      if (!answer.keyIsKept) setBootIdBeforeDial(error, undefined);
      throw error;
    }
  }

  async #repeat(
    request: CallCreateRequest,
    key: string,
    options: CreateCallOptions & { expectedBootId: string },
  ): Promise<CreateCallResult> {
    const { expectedBootId } = options;
    if (options.idempotencyKey === undefined) {
      throw new GossipInputError('createCall', 'idempotencyKey', 'must be the one of the earlier dial when expectedBootId is given');
    }
    if (!BOOT_ID.test(expectedBootId)) throw new GossipInputError('createCall', 'expectedBootId', 'is not a boot id');
    const answer = await this.#askAgain(request, key, options, expectedBootId);
    if ('call' in answer) return answer;
    const error = new GossipRepeatError(answer.reason === 'boot_changed' ? 'boot_changed' : 'unanswered', answer.reason, answer.bootId);
    if (answer.keyIsKept) setBootIdBeforeDial(error, expectedBootId);
    throw error;
  }

  async #dial(
    request: CallCreateRequest,
    key: string,
    options: RequestOptions,
    expectedBootId?: string,
  ): Promise<CreateCallResult> {
    try {
      const answer = await this.#send<Call>(
        {
          operation: 'createCall',
          method: 'POST',
          path: '/v1/calls',
          body: request,
          headers: {
            'idempotency-key': key,
            ...(expectedBootId === undefined ? {} : { 'x-gossip-expected-boot-id': expectedBootId }),
          },
          shape: callShape,
        },
        { signal: options.signal, timeoutMs: options.timeoutMs ?? this.#deps.dialTimeoutMs },
      );
      return {
        call: answer.body,
        idempotencyKey: key,
        replayed: answer.headers.get('idempotent-replayed') === 'true',
        bootId: answer.bootId,
      };
    } catch (error) {
      if (error instanceof GossipApiError && error.code === 'not_found' && error.details['resource'] === 'trunk') {
        this.#deps.unknownTrunk(request.trunk_id);
      }
      throw error;
    }
  }

  /**
   * Sends the dial again to learn what became of it, for as long as the edge is the process `bootId`.
   * Resolves without a call when that cannot be learned, and rejects only with an answer about the
   * call that this process gave after it had looked the key up: a refusal, which means there is no
   * call, or that the INVITE may be out.
   */
  async #askAgain(
    request: CallCreateRequest,
    key: string,
    options: CreateCallOptions,
    bootId: string,
  ): Promise<CreateCallResult | Unanswered> {
    const { signal } = options;
    const deadline = monotonicMs() + (options.recoverMs ?? DEFAULT_RECOVER_MS);
    let reason = 'timeout';
    let wait = 0;
    while (monotonicMs() + wait < deadline) {
      if (wait > 0) await sleep(wait, signal);
      if (signal?.aborted) return { keyIsKept: true, reason: 'aborted' };
      try {
        const left = Math.max(1, deadline - monotonicMs());
        const health = await this.#deps.health({ signal, timeoutMs: Math.min(left, 5_000) });
        if (health.boot_id !== bootId) {
          this.#deps.logger.warn(
            { old_boot_id: bootId, boot_id: health.boot_id },
            'gossip: the edge restarted while a dial was open; not dialling again',
          );
          return { keyIsKept: false, reason: 'boot_changed', bootId: health.boot_id };
        }
        const timeoutMs = Math.min(Math.max(1, deadline - monotonicMs()), options.timeoutMs ?? this.#deps.dialTimeoutMs);
        return await this.#dial(request, key, { signal, timeoutMs }, bootId);
      } catch (error) {
        if (!(error instanceof GossipError)) throw error;
        reason = error.code;
        if (error.operation !== 'createCall') {
          if (!error.retryable) return { keyIsKept: true, reason };
        } else if (error instanceof GossipApiError && error.bootId !== undefined) {
          const { reason: why } = error.details;
          // An older edge does not know the header. Its refusal after a restart is about this repeat only.
          const elsewhere = error.bootId !== bootId && isAboutTheCall(error);
          if (elsewhere || (error.code === 'idempotency_conflict' && why === 'boot_id_mismatch')) {
            this.#deps.logger.warn(
              { old_boot_id: bootId, boot_id: error.bootId },
              'gossip: the edge restarted while a dial was open and refused the repeat',
            );
            return { keyIsKept: false, reason: 'boot_changed', bootId: error.bootId };
          }
          if (isAboutTheCall(error)) {
            if (hasKey(error)) setBootIdBeforeDial(error, bootId);
            throw error;
          }
          if (error.code !== 'idempotency_conflict' || why !== 'in_progress') {
            return { keyIsKept: error.code !== 'internal_error', reason };
          }
        } else if (error instanceof GossipApiError) {
          // From something in between. It may be over in a moment, or it refuses us for good.
          if (error.status < 500 && error.status !== 429) return { keyIsKept: true, reason };
        } else if (error instanceof GossipInputError || error.code === 'unexpected_redirect') {
          return { keyIsKept: true, reason };
        }
        wait = error.retryAfterMs ?? 500;
      }
      if (options.recover === false) break;
    }
    return { keyIsKept: true, reason };
  }

  /** Live calls, and ended calls for 24 hours. For reconciling, not for polling. */
  async get(callId: string, options: RequestOptions = {}): Promise<Call> {
    const path = callPath('getCall', callId);
    return (await this.#send<Call>({ operation: 'getCall', method: 'GET', path, shape: callShape }, options)).body;
  }

  /**
   * Hangs up. A call that has already ended (or that a restarted edge no longer knows) resolves
   * with `ended: true`; otherwise the `hangup` callback follows.
   */
  async hangup(callId: string, options: RequestOptions = {}): Promise<{ ended: boolean }> {
    const path = callPath('hangUpCall', callId);
    try {
      await this.#send({ operation: 'hangUpCall', method: 'DELETE', path }, options);
      return { ended: false };
    } catch (error) {
      if (isNotFound(error, 'call')) return { ended: true };
      throw error;
    }
  }

  /** Records the rest of a live call. `started` is false when recording was already on. */
  async startRecording(callId: string, options: RequestOptions = {}): Promise<{ recording: CallRecording; started: boolean }> {
    const path = `${callPath('startRecording', callId)}/recording`;
    const answer = await this.#send<CallRecording>(
      { operation: 'startRecording', method: 'POST', path, shape: recordingShape },
      options,
    );
    return { recording: answer.body, started: answer.status === 202 };
  }

  /**
   * Presigned URL of an uploaded recording, valid for a few minutes. Whoever has it can download the
   * file, so do not log it. A recording that is still uploading rejects with `conflict` and
   * `retryable: true`.
   */
  async recordingUrl(callId: string, options: RequestOptions = {}): Promise<string> {
    const path = `${callPath('getRecording', callId)}/recording`;
    const answer = await this.#send(
      { operation: 'getRecording', method: 'GET', path, redirectExpected: true },
      options,
    );
    const location = answer.headers.get('location');
    if (answer.status !== 302 || !location) {
      throw new GossipResponseError('malformed_response', 'getRecording', answer.status, 'no redirect to the recording', {
        bootId: answer.bootId,
      });
    }
    return location;
  }
}

/** Nothing the edge said about the dial has arrived: no answer, an unreadable one, or one of a proxy. */
function isLost(error: GossipError): boolean {
  return !(error instanceof GossipApiError) || error.bootId === undefined;
}

/** The edge has an earlier dial, or this one, under the key and gives the same answer again. */
function hasKey(error: GossipError): boolean {
  if (!(error instanceof GossipApiError)) return false;
  const { reason } = error.details;
  return (
    (error.code === 'internal_error' && reason === 'invite_maybe_sent') ||
    (error.code === 'idempotency_conflict' && reason === 'in_progress')
  );
}

/** Why asking again gave no answer, and whether it may be done once more. */
interface Unanswered {
  keyIsKept: boolean;
  reason: string;
  bootId?: string;
}

/**
 * True for an answer that the edge gives only after its key lookup found neither a call nor a
 * running attempt, or that it had stored under the key. Everything the edge checks earlier (the
 * token, the body, the key's own body) says nothing about the call, and neither does a code this
 * version does not know.
 */
function isAboutTheCall(error: GossipApiError): boolean {
  const { details } = error;
  switch (error.code) {
    case 'auth_rejected':
    case 'refused':
    case 'not_sent':
    case 'trunk_down':
    case 'quota_exceeded':
    case 'capacity_exceeded':
    case 'draining':
    case 'destination_not_allowed':
    case 'url_not_allowed':
      return true;
    case 'rate_limited':
      return details['reason'] !== 'auth_failures';
    case 'internal_error':
      // Without a reason the edge cannot tell, or is an older one, which has dropped the key.
      return details['reason'] === 'invite_maybe_sent' || details['reason'] === 'invite_not_sent';
    case 'not_found':
      return details['resource'] === 'trunk';
    case 'invalid_request':
      return ['number_not_dialable_on_trunk', 'caller_id_not_allowed', 'no_recording_bucket'].includes(String(details['problem']));
    default:
      return false;
  }
}

export class TrunksApi {
  readonly #send: Send;

  /** @internal */
  constructor(send: Send) {
    this.#send = send;
  }

  /** Creates or fully replaces a trunk. The same body and DNS answers again change nothing on the edge. */
  async put(trunkId: string, config: TrunkConfig, options: RequestOptions = {}): Promise<PutResult<Trunk>> {
    const path = trunkPath('putTrunk', trunkId);
    const answer = await this.#send<Trunk>(
      { operation: 'putTrunk', method: 'PUT', path, body: config, shape: trunkShape },
      options,
    );
    return { value: answer.body, created: answer.status === 201, bootId: answer.bootId };
  }

  async get(trunkId: string, options: RequestOptions = {}): Promise<Trunk> {
    const path = trunkPath('getTrunk', trunkId);
    return (await this.#send<Trunk>({ operation: 'getTrunk', method: 'GET', path, shape: trunkShape }, options)).body;
  }

  async list(options: ListOptions = {}): Promise<Page<Trunk>> {
    return (await listPage<Trunk>(this.#send, 'listTrunks', '/v1/trunks', trunkShape, options)).body;
  }

  /** Every trunk of this consumer. */
  listAll(options: RequestOptions = {}): Promise<Trunk[]> {
    return listAll<Trunk>(this.#send, 'listTrunks', '/v1/trunks', trunkShape, options);
  }

  /** Rejects with `conflict` (`details.did_count`) while numbers point at the trunk. Live calls go on. */
  async delete(trunkId: string, options: RequestOptions = {}): Promise<void> {
    await this.#send({ operation: 'deleteTrunk', method: 'DELETE', path: trunkPath('deleteTrunk', trunkId) }, options);
  }

  /** Probes the trunk now; takes up to 5 s. A failed probe resolves too: read `result`. */
  async check(trunkId: string, options: RequestOptions = {}): Promise<TrunkCheckResult> {
    const path = `${trunkPath('checkTrunk', trunkId)}/check`;
    const spec = { operation: 'checkTrunk', method: 'POST', path, shape: trunkCheckShape } as const;
    return (await this.#send<TrunkCheckResult>(spec, options)).body;
  }
}

export class DidsApi {
  readonly #send: Send;

  /** @internal */
  constructor(send: Send) {
    this.#send = send;
  }

  /** Claims or updates a number (E.164 with `+`). Its trunk must exist first. */
  async put(number: string, config: DidConfig, options: RequestOptions = {}): Promise<PutResult<Did>> {
    const path = didPath('putDid', number);
    const answer = await this.#send<Did>(
      { operation: 'putDid', method: 'PUT', path, body: config, shape: didShape },
      options,
    );
    return { value: answer.body, created: answer.status === 201, bootId: answer.bootId };
  }

  async get(number: string, options: RequestOptions = {}): Promise<Did> {
    const path = didPath('getDid', number);
    return (await this.#send<Did>({ operation: 'getDid', method: 'GET', path, shape: didShape }, options)).body;
  }

  async list(options: ListOptions & { trunkId?: string } = {}): Promise<Page<Did>> {
    const extra: Record<string, string> = options.trunkId ? { trunk_id: options.trunkId } : {};
    return (await listPage<Did>(this.#send, 'listDids', '/v1/dids', didShape, options, extra)).body;
  }

  /** Every number of this consumer. */
  listAll(options: RequestOptions = {}): Promise<Did[]> {
    return listAll<Did>(this.#send, 'listDids', '/v1/dids', didShape, options);
  }

  async delete(number: string, options: RequestOptions = {}): Promise<void> {
    await this.#send({ operation: 'deleteDid', method: 'DELETE', path: didPath('deleteDid', number) }, options);
  }
}

/** True for the edge's "there is no such ...", not for a 404 from a wrong address or path. */
export function isNotFound(error: unknown, resource: 'call' | 'trunk' | 'did'): boolean {
  return error instanceof GossipApiError && error.code === 'not_found' && error.details['resource'] === resource;
}

async function listPage<T>(
  send: Send,
  operation: Operation,
  path: string,
  item: Check,
  options: ListOptions,
  extra: Record<string, string> = {},
): Promise<Answer<Page<T>>> {
  checkOption(operation, 'limit', options.limit, { max: LIST_PAGE, integer: true });
  const query = new URLSearchParams(extra);
  if (options.limit !== undefined) query.set('limit', String(options.limit));
  if (options.cursor !== undefined) query.set('cursor', options.cursor);
  const suffix = query.size > 0 ? `?${query}` : '';
  return send<Page<T>>({ operation, method: 'GET', path: path + suffix, shape: pageShape(item) }, options);
}

async function listAll<T>(
  send: Send,
  operation: Operation,
  path: string,
  item: Check,
  options: RequestOptions,
): Promise<T[]> {
  const items: T[] = [];
  const seen = new Set<string>();
  let cursor: string | undefined;
  do {
    const page: Answer<Page<T>> = await listPage<T>(send, operation, path, item, {
      ...options,
      limit: LIST_PAGE,
      ...(cursor === undefined ? {} : { cursor }),
    });
    items.push(...page.body.items);
    const next = page.body.next_cursor ?? undefined;
    // A page that was there before would be followed for ever.
    if (next !== undefined && (seen.has(next) || seen.size >= MAX_PAGES)) {
      throw new GossipResponseError('malformed_response', operation, page.status, 'the cursor does not advance', {
        bootId: page.bootId,
      });
    }
    if (next !== undefined) seen.add(next);
    cursor = next;
  } while (cursor !== undefined);
  return items;
}

function callPath(operation: Operation, id: string): string {
  if (!CALL_ID.test(id)) throw new GossipInputError(operation, 'callId', 'is not a call id');
  return `/v1/calls/${id}`;
}

function trunkPath(operation: Operation, id: string): string {
  if (!TRUNK_ID.test(id)) {
    throw new GossipInputError(operation, 'trunkId', 'must be 1 to 64 of A-Z a-z 0-9 _ . - and start with a letter or digit');
  }
  return `/v1/trunks/${id}`;
}

function didPath(operation: Operation, number: string): string {
  if (!E164.test(number)) throw new GossipInputError(operation, 'number', "must be E.164: '+' then 7 to 15 digits");
  return `/v1/dids/${encodeURIComponent(number)}`;
}

/**
 * Follows the boot id over answers that can arrive out of order. A slow answer of the old process
 * must not look like another restart, so an answer changes the boot id only when its request
 * began after the current one was seen. Should it have come from a newer process after all, the
 * next request finds out.
 */
class BootTracker {
  current: string | undefined;
  #clock = 0;
  #currentSince = 0;

  /** Marks the start of a request. */
  tick(): number {
    return ++this.#clock;
  }

  /** Records an answer; true when `current` changed. */
  see(bootId: string, startedAt: number): boolean {
    if (bootId === this.current) return false;
    if (this.current !== undefined && startedAt <= this.#currentSince) return false;
    this.current = bootId;
    this.#currentSince = this.#clock;
    return true;
  }
}

function checkBaseUrl(baseUrl: string): string {
  let url: URL;
  try {
    url = new URL(baseUrl);
  } catch {
    throw new GossipInputError('GossipClient', 'baseUrl', 'is not a URL');
  }
  if (url.protocol !== 'http:' && url.protocol !== 'https:') {
    throw new GossipInputError('GossipClient', 'baseUrl', 'must be http:// or https://');
  }
  if (url.username || url.password || url.search || url.hash) {
    throw new GossipInputError('GossipClient', 'baseUrl', 'must not have credentials, a query or a fragment');
  }
  return (url.origin + url.pathname).replace(/\/+$/, '');
}

function checkOption(operation: string, field: string, value: number | undefined, range?: NumberRange): void {
  const problem = value === undefined ? undefined : numberProblem(value, range);
  if (problem) throw new GossipInputError(operation, field, problem);
}

function isToken(value: unknown): value is string {
  return typeof value === 'string' && /^[\x21-\x7E]+$/.test(value);
}

interface WireError {
  code: string;
  message: string;
  sip_status?: number | null;
  retry_after_s?: number | null;
  details?: Record<string, unknown>;
}

function apiError(
  operation: Operation,
  response: Response,
  error: WireError,
  context: { bootId: string | undefined; requestId: string | undefined; traceId: string | undefined },
): GossipApiError {
  const seconds = error.retry_after_s ?? Number(header(response, 'retry-after') ?? Number.NaN);
  const details = error.details;
  return new GossipApiError({
    operation,
    status: response.status,
    code: error.code,
    message: error.message,
    sipStatus: error.sip_status ?? null,
    // The edge never asks for more than an hour.
    retryAfterMs: Number.isFinite(seconds) && seconds > 0 ? Math.min(seconds, 3600) * 1000 : undefined,
    details: typeof details === 'object' && details !== null ? details : {},
    ...context,
  });
}

/** A body with a BigInt or a cycle is a mistake in the arguments, and nothing was sent. */
function toJson(operation: Operation, body: unknown): string {
  try {
    return JSON.stringify(body);
  } catch {
    throw new GossipInputError(operation, 'body', 'cannot be written as JSON');
  }
}

function header(response: Response | undefined, name: string): string | undefined {
  return response?.headers.get(name) ?? undefined;
}

function parseJson(text: string): unknown {
  try {
    return JSON.parse(text);
  } catch {
    return undefined;
  }
}

/** The body as text, or `undefined` when it is larger than anything the edge sends. */
async function readText(response: Response): Promise<string | undefined> {
  if (!response.body) return '';
  const reader = response.body.getReader();
  const decoder = new TextDecoder();
  let text = '';
  let size = 0;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) return text + decoder.decode();
    size += value.byteLength;
    if (size > MAX_BODY_BYTES) {
      reader.cancel().catch(() => {});
      return undefined;
    }
    text += decoder.decode(value, { stream: true });
  }
}

/** Releases the connection of an answer whose body nobody reads. */
function discard(response: Response): void {
  response.body?.cancel().catch(() => {});
}

/** An injected `fetch` may ignore the signal; the time-out must hold all the same. */
function untilAborted<T>(work: Promise<T>, signal: AbortSignal): Promise<T> {
  return new Promise<T>((resolve, reject) => {
    const abort = () => reject(new Error('aborted'));
    if (signal.aborted) abort();
    signal.addEventListener('abort', abort, { once: true });
    work.then(resolve, reject).finally(() => signal.removeEventListener('abort', abort));
  });
}

const NEVER_CONNECTED = new Set(['UND_ERR_CONNECT_TIMEOUT', 'ENOTFOUND', 'EAI_AGAIN', 'EAI_FAIL', 'EAI_NODATA']);

/**
 * The code of the system error inside a failed `fetch`, and whether it proves that no connection
 * was ever made. Only errors of the connect step count: the same code on an established
 * connection means the request may have arrived.
 */
function systemError(error: unknown): { code: string | undefined; neverConnected: boolean } {
  let current: unknown = error;
  for (let depth = 0; depth < 5 && typeof current === 'object' && current !== null; depth++) {
    const { code, syscall, errors, cause } = current as {
      code?: unknown;
      syscall?: unknown;
      errors?: unknown;
      cause?: unknown;
    };
    // Several addresses were tried (AggregateError): all of them must have failed to connect.
    if (Array.isArray(errors) && errors.length > 0) {
      const all = errors.map(systemError);
      return { code: all[0]?.code, neverConnected: all.every((e) => e.neverConnected) };
    }
    if (typeof code === 'string' && /^[A-Z][A-Z0-9_]{0,63}$/.test(code)) {
      return { code, neverConnected: NEVER_CONNECTED.has(code) || syscall === 'connect' };
    }
    current = cause;
  }
  return { code: undefined, neverConnected: false };
}

export function errorName(error: unknown): string {
  return error instanceof Error ? error.name : typeof error;
}
