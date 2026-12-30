import { randomBytes } from 'node:crypto';
import { createServer, type Server } from 'node:http';
import { type AddressInfo, isIP } from 'node:net';
import { requestSchemas } from '../generated/request-schemas.js';
import { BOOT_ID, CALL_ID, E164, TRUNK_ID } from '../ids.js';
import { canonicalJson } from '../sync/desired.js';
import type {
  Call,
  CallCreateRequest,
  Did,
  DidConfig,
  EdgeStartedCallback,
  ErrorCode,
  Health,
  Trunk,
  TrunkConfig,
} from '../types.js';
import { dialProblem, isUrlAllowed, resolveHost, sourceProblem, violations } from './request-checks.js';
import { type SignedRequest, signRequest } from './signed-request.js';

const DEFAULT_TOKEN = 'test-control-token';
const DEFAULT_SECRET = 'test-callback-secret-0123456789abcdef';

/** Cursors are opaque: a client must not be able to pass an id for one. */
const CURSOR_PREFIX = 't1:';

export interface FakeEdgeOptions {
  /** Default `voice-core`. */
  consumer?: string;
  /** Default `test-control-token`. */
  token?: string;
  /** Callback secrets. */
  secrets?: string[];
  callbackUrl?: string;
  /** Receives callbacks and resolves to the HTTP status you answer. Default: a real POST to the URL. */
  deliver?: (request: SignedRequest) => Promise<number> | number;
  /** As the operator's `GOSSIP_ALLOW_PRIVATE_TRUNK_HOSTS`. */
  allowPrivateTrunkHosts?: boolean;
  /** As the operator's `GOSSIP_CONSUMER_<ID>_ALLOWED_URL_PREFIXES`. Without it every host is allowed, which no real edge does. */
  allowedUrlPrefixes?: string[];
  /** As the operator's `GOSSIP_ALLOW_INSECURE_URLS`: `http:` and `ws:`, too. Default true, for tests on loopback. */
  allowInsecureUrls?: boolean;
  /** The audio clips the operator installed, for `fallback_clip_id`. Default none. */
  clips?: string[];
  /** Default 50. */
  maxTrunks?: number;
  /** Default 10 000. */
  maxDids?: number;
}

export interface FakeRequest {
  method: string;
  /** Without the query, percent-decoded. */
  path: string;
  headers: Record<string, string>;
  body: unknown;
}

export interface Fault {
  method?: string;
  /** Matches the decoded path, for example `/^\/v1\/trunks\/main$/`. */
  path?: RegExp;
  /** How many matching requests it hits. Default 1; `Infinity` until `clearFaults()`. */
  times?: number;
  /**
   * - `refuse`: nothing listens, so the request certainly did not arrive.
   * - `hang`: no answer until the client gives up; the request is not carried out.
   * - `lose_response`: the request is carried out, then the connection breaks.
   * - `answer`: `status` with the error `code`, or with the raw `body`. A raw body comes from
   *   something between you and the edge, so it has none of the edge's headers.
   * - `invite_maybe_sent`: the edge fails after the INVITE. A dial that would have worked gets a 500
   *   with `details.call_id`, the same again for the same key, and the edge ends the call.
   * - `invite_not_sent`: the edge fails before the INVITE. A dial that would have worked gets a 500,
   *   there is no call, and the same key may dial.
   */
  kind: 'refuse' | 'hang' | 'lose_response' | 'answer' | 'invite_maybe_sent' | 'invite_not_sent';
  status?: number;
  code?: ErrorCode;
  retryAfterS?: number;
  details?: Record<string, unknown>;
  body?: string;
  headers?: Record<string, string>;
}

interface Reply {
  status: number;
  headers: Record<string, string>;
  body: string;
}

interface StoredTrunk {
  trunk: Trunk;
  config: TrunkConfig;
  /** What the edge compares to see whether a PUT changes anything. */
  key: string;
}

interface StoredCall {
  call: Call;
  callbackUrl: string | undefined;
  sequence: number;
}

/** Looks like the system error that Node's `fetch` puts in `cause`. */
class ConnectionProblem extends Error {
  constructor(
    readonly code: 'ECONNREFUSED' | 'ECONNRESET',
    readonly syscall: 'connect' | 'read',
  ) {
    super(code);
  }
}

/**
 * An edge without SIP, for tests: the control API over in-memory tables, with the rules of the real
 * one that matter to a consumer. It refuses the bodies, URLs, numbers and addresses that the real one
 * refuses. Trunks and numbers are gone after `restart()`; an identical PUT
 * changes nothing; a changed DNS answer replaces the trunk; a trunk with numbers cannot be deleted;
 * idempotency keys replay.
 *
 * What it does not do: channels, calls per second and every other limit except the numbers of trunks
 * and DIDs; `trunk_down`; the limit on failed logins; the size of a body; the operator's own lists of
 * destinations and numbers; `own_address` for the address of the edge itself; an answer for the
 * recording of a call. It takes documentation addresses such as 203.0.113.10, which a real edge
 * refuses, so that tests need no real one. When a request has several mistakes it may name another one.
 *
 * Give `edge.fetch` to a `GossipClient` to stay inside the process (works with fake timers), or
 * `await edge.listen()` for a real HTTP server.
 */
export class FakeEdge {
  readonly consumer: string;
  readonly token: string;
  readonly secrets: string[];
  /** Every request that arrived, oldest first. It holds passwords and tokens: do not print it. */
  readonly requests: FakeRequest[] = [];
  /**
   * Host name to addresses. A host that is not here has 203.0.113.10. An empty list is a name that
   * does not exist (`no_addresses`); `null` a name server that does not answer (`unresolvable`).
   */
  readonly dns = new Map<string, string[] | null>();
  /** Every callback the edge tried to deliver. */
  readonly sent: SignedRequest[] = [];

  callbackUrl: string;
  bootId = newId('boot');
  draining = false;
  /** How often an existing trunk was replaced: each time costs a registration on a real edge. */
  replacements = 0;
  /** Runs before every request that arrived is carried out: a place for races. */
  onRequest: ((request: FakeRequest) => Promise<void> | void) | undefined;

  readonly #options: FakeEdgeOptions;
  readonly #trunks = new Map<string, StoredTrunk>();
  readonly #dids = new Map<string, Did>();
  readonly #foreignNumbers = new Set<string>();
  readonly #calls = new Map<string, StoredCall>();
  readonly #keys = new Map<string, { body: string; reply: Reply }>();
  readonly #faults: { fault: Fault; left: number }[] = [];
  #startedAt = new Date();
  #down = false;
  #lastTimestamp = 0;
  #server: Server | undefined;

  constructor(options: FakeEdgeOptions = {}) {
    this.#options = options;
    this.consumer = options.consumer ?? 'voice-core';
    this.token = options.token ?? DEFAULT_TOKEN;
    this.secrets = options.secrets ?? [DEFAULT_SECRET];
    this.callbackUrl = options.callbackUrl ?? 'https://voice.example.com/hooks/gossip';
  }

  // --- State ---------------------------------------------------------------------------------------

  /** The trunk ids on the edge, sorted. */
  get trunkIds(): string[] {
    return [...this.#trunks.keys()].sort();
  }

  /** The numbers on the edge with their trunks. */
  get numbers(): Record<string, string> {
    return Object.fromEntries([...this.#dids.values()].map((d) => [d.number, d.trunk_id]).sort());
  }

  /** Calls placed since the last start. */
  get callIds(): string[] {
    return [...this.#calls.keys()];
  }

  trunk(id: string): Trunk | undefined {
    return this.#trunks.get(id)?.trunk;
  }

  /** What was pushed, password included. */
  trunkConfig(id: string): TrunkConfig | undefined {
    return this.#trunks.get(id)?.config;
  }

  /** Changes the edge behind the sync's back, like another replica or a person with curl. */
  setTrunk(id: string, config: TrunkConfig): void {
    const { status, body } = this.#putTrunk(id, config);
    if (status >= 300) throw new Error(`the fake edge refused the trunk: ${body}`);
  }

  setDid(number: string, config: DidConfig): void {
    const { status, body } = this.#putDid(number, config);
    if (status >= 300) throw new Error(`the fake edge refused the number: ${body}`);
  }

  removeTrunk(id: string): void {
    this.#trunks.delete(id);
  }

  removeDid(number: string): void {
    this.#dids.delete(number);
  }

  /** Marks a number as held by another consumer. */
  setForeignNumber(number: string, foreign = true): void {
    if (foreign) this.#foreignNumbers.add(number);
    else this.#foreignNumbers.delete(number);
  }

  /** A new process: new boot id, empty tables. Sends nothing by itself; see `sendEdgeStarted`. */
  restart(bootId: string = newId('boot')): string {
    this.bootId = bootId;
    this.#startedAt = new Date();
    this.draining = false;
    this.#trunks.clear();
    this.#dids.clear();
    this.#calls.clear();
    this.#keys.clear();
    this.#down = false;
    return bootId;
  }

  /** Nothing listens until `up()` or `restart()`. */
  down(): void {
    this.#down = true;
  }

  up(): void {
    this.#down = false;
  }

  /** Makes requests fail. Faults are tried in the order they were added. */
  fail(fault: Fault): void {
    this.#faults.push({ fault, left: fault.times ?? 1 });
  }

  clearFaults(): void {
    this.#faults.length = 0;
  }

  /** The requests so far as `PUT /v1/trunks/main`; with `method` only those. */
  log(method?: string): string[] {
    return this.requests.filter((r) => !method || r.method === method).map((r) => `${r.method} ${r.path}`);
  }

  // --- Callbacks -----------------------------------------------------------------------------------

  /** Signs and delivers one event. Resolves to the status your handler answered. */
  async deliver(event: object, options: { url?: string; attempt?: number } = {}): Promise<number> {
    const request = signRequest({
      url: options.url ?? this.callbackUrl,
      body: event,
      consumer: this.consumer,
      secrets: this.secrets,
      attempt: options.attempt ?? 1,
    });
    this.sent.push(request);
    if (this.#options.deliver) return this.#options.deliver(request);
    const response = await fetch(request.url, { method: 'POST', headers: request.headers, body: request.body });
    await response.arrayBuffer();
    return response.status;
  }

  edgeStarted(bootId: string = this.bootId): EdgeStartedCallback {
    return {
      event: 'edge-started',
      event_id: newId('evt'),
      consumer: this.consumer,
      occurred_at: new Date().toISOString(),
      boot_id: bootId,
    };
  }

  sendEdgeStarted(): Promise<number> {
    return this.deliver(this.edgeStarted());
  }

  /** Lets a dialled call ring and answers it, with the callbacks of a real one. */
  async answer(callId: string): Promise<void> {
    const stored = this.#storedCall(callId);
    const { call } = stored;
    call.state = 'ringing';
    call.timings.ringing_at = new Date().toISOString();
    await this.#callEvent(stored, 'ringing', { sip_status: 180 });
    const now = new Date().toISOString();
    Object.assign(call, { state: 'answered', answered: true, codec: 'pcma', ring_ms: 0 });
    call.timings.answered_at = now;
    await this.#callEvent(stored, 'answer', { codec: 'pcma', answered_at: now, ring_ms: 0 });
  }

  /** Ends a call and sends its `hangup`. */
  async end(
    callId: string,
    outcome: Partial<Pick<Call, 'status' | 'reason' | 'sip_status' | 'ended_by'>> = {},
  ): Promise<void> {
    const stored = this.#storedCall(callId);
    const { call } = stored;
    Object.assign(call, {
      state: 'ended',
      status: outcome.status ?? (call.answered ? 'completed' : 'no_answer'),
      reason: outcome.reason ?? null,
      sip_status: outcome.sip_status ?? null,
      ended_by: outcome.ended_by ?? 'remote',
      ring_ms: call.ring_ms ?? 0,
      talk_ms: 0,
      duration_s: 0,
    });
    call.timings.ended_at = new Date().toISOString();
    const { status, reason, sip_status, q850, ended_by, answered, duration_s, ring_ms, talk_ms, timings } = call;
    const ending = { status, reason, sip_status, q850, ended_by, answered, duration_s, ring_ms, talk_ms, timings };
    await this.#callEvent(stored, 'hangup', { ...ending, recording_pending: false });
  }

  #storedCall(callId: string): StoredCall {
    const stored = this.#calls.get(callId);
    if (!stored) throw new Error('no such call on the fake edge');
    return stored;
  }

  async #callEvent(stored: StoredCall, event: string, fields: object): Promise<void> {
    const { call } = stored;
    const body = {
      event,
      event_id: newId('evt'),
      sequence: ++stored.sequence,
      call_id: call.id,
      consumer: this.consumer,
      direction: call.direction,
      occurred_at: new Date().toISOString(),
      client_ref: call.client_ref,
      to: call.to,
      from: call.from,
      trunk_id: call.trunk_id,
      sip_call_id: call.sip_call_id,
      ...fields,
    };
    await this.deliver(body, stored.callbackUrl ? { url: stored.callbackUrl } : {});
  }

  // --- Transport -----------------------------------------------------------------------------------

  /** A `fetch` that talks to this edge without a network. */
  readonly fetch: typeof fetch = async (input, init) => {
    const url = new URL(input instanceof Request ? input.url : String(input));
    const headers = Object.fromEntries(new Headers(init?.headers).entries());
    try {
      const signal = init?.signal ?? undefined;
      const reply = await this.#handle(init?.method ?? 'GET', url, headers, String(init?.body ?? ''), signal);
      const noBody = reply.status === 204 || reply.status === 304;
      return new Response(noBody ? null : reply.body, { status: reply.status, headers: reply.headers });
    } catch (error) {
      if (error instanceof ConnectionProblem) throw new TypeError('fetch failed', { cause: error });
      throw error;
    }
  };

  /** Starts a real HTTP server on loopback and resolves to its base URL. */
  async listen(port = 0): Promise<string> {
    const server = createServer((req, res) => {
      const gone = new AbortController();
      res.on('close', () => gone.abort());
      const chunks: Buffer[] = [];
      req.on('data', (chunk: Buffer) => chunks.push(chunk));
      req.on('end', () => {
        const url = new URL(req.url ?? '/', 'http://edge.example.com');
        const headers = Object.fromEntries(
          Object.entries(req.headers).map(([name, v]) => [name, Array.isArray(v) ? v.join(', ') : (v ?? '')]),
        );
        this.#handle(req.method ?? 'GET', url, headers, Buffer.concat(chunks).toString('utf8'), gone.signal)
          .then((reply) => res.writeHead(reply.status, reply.headers).end(reply.body))
          // The nearest thing to a connection problem that a listening server can do.
          .catch(() => req.socket.destroy());
      });
    });
    await new Promise<void>((resolve, reject) => {
      server.once('error', reject);
      server.listen(port, '127.0.0.1', resolve);
    });
    this.#server = server;
    return `http://127.0.0.1:${(server.address() as AddressInfo).port}`;
  }

  async close(): Promise<void> {
    const server = this.#server;
    this.#server = undefined;
    if (!server) return;
    server.closeAllConnections();
    await new Promise<void>((resolve) => server.close(() => resolve()));
  }

  async #handle(
    method: string,
    url: URL,
    headers: Record<string, string>,
    rawBody: string,
    signal: AbortSignal | undefined,
  ): Promise<Reply> {
    const path = decodeURIComponent(url.pathname);
    const fault = this.#takeFault(method, path);
    if (this.#down || fault?.kind === 'refuse') throw new ConnectionProblem('ECONNREFUSED', 'connect');
    const request: FakeRequest = { method, path, headers, body: parse(rawBody) };
    this.requests.push(request);
    await this.onRequest?.(request);
    if (fault?.kind === 'hang') {
      await new Promise<void>((resolve) => {
        if (signal?.aborted) resolve();
        signal?.addEventListener('abort', () => resolve(), { once: true });
      });
      throw new ConnectionProblem('ECONNRESET', 'read');
    }
    if (fault?.kind === 'answer') return this.#faultReply(fault);
    const reply = this.#route(request, url, fault?.kind);
    if (fault?.kind === 'lose_response') throw new ConnectionProblem('ECONNRESET', 'read');
    return reply;
  }

  #takeFault(method: string, path: string): Fault | undefined {
    const found = this.#faults.find(
      ({ fault, left }) =>
        left > 0 && (!fault.method || fault.method === method) && (!fault.path || fault.path.test(path)),
    );
    if (found) found.left--;
    return found?.fault;
  }

  #faultReply(fault: Fault): Reply {
    const status = fault.status ?? 500;
    const reply = fault.code
      ? this.#error(status, fault.code, fault.details, fault.retryAfterS)
      : { status, headers: { 'content-type': 'application/json' }, body: fault.body ?? '' };
    return { ...reply, headers: { ...reply.headers, ...fault.headers } };
  }

  // --- Control API ---------------------------------------------------------------------------------

  #headers(): Record<string, string> {
    return {
      'content-type': 'application/json',
      'x-gossip-boot-id': this.bootId,
      'x-request-id': randomBytes(16).toString('hex'),
    };
  }

  #json(status: number, body: unknown, extra: Record<string, string> = {}): Reply {
    return { status, headers: { ...this.#headers(), ...extra }, body: status === 204 ? '' : JSON.stringify(body) };
  }

  #error(status: number, code: ErrorCode, details: Record<string, unknown> = {}, retryAfterS?: number): Reply {
    const error = {
      code,
      message: `${code} (fake edge)`,
      sip_status: null,
      retry_after_s: retryAfterS ?? null,
      details,
    };
    return this.#json(status, { error }, retryAfterS ? { 'retry-after': String(retryAfterS) } : {});
  }

  #notFound(resource: string, id: string): Reply {
    return this.#error(404, 'not_found', { resource, id });
  }

  #invalid(field: string, problem: string): Reply {
    return this.#error(400, 'invalid_request', { field, problem });
  }

  #violation(schema: keyof typeof requestSchemas, body: unknown): Reply | undefined {
    if (body === undefined) return this.#invalid('body', 'invalid');
    const first = violations(requestSchemas[schema], body)[0];
    return first && this.#invalid(first.field, first.problem);
  }

  #urlProblem(field: string, url: string | undefined, scheme: 'https' | 'wss'): Reply | undefined {
    const { allowedUrlPrefixes, allowInsecureUrls = true } = this.#options;
    if (url === undefined || isUrlAllowed(url, scheme, allowedUrlPrefixes, allowInsecureUrls)) return undefined;
    // Without the query, where the token is.
    return this.#error(422, 'url_not_allowed', { field, url: url.split(/[?#]/)[0]! });
  }

  #route(request: FakeRequest, { pathname, searchParams: query }: URL, fault: Fault['kind'] | undefined): Reply {
    const { method, path, headers, body } = request;
    if (path === '/v1/health' && !headers['authorization']) return this.#json(200, this.#health(false));
    if (headers['authorization'] !== `Bearer ${this.token}`) return this.#error(401, 'unauthorized');
    // An encoded slash belongs to the id.
    const [, , resource = '', id, action] = pathname.split('/').map(decodeURIComponent);
    // Path parameters come before the body.
    const pattern = { trunks: TRUNK_ID, dids: E164, calls: CALL_ID }[resource];
    if (id !== undefined && pattern && !pattern.test(id)) {
      const name = { trunks: 'trunk', dids: 'did', calls: 'call' }[resource]!;
      return (method === 'PUT' || id.includes('/')) && resource !== 'calls'
        ? this.#invalid(resource === 'dids' ? 'number' : 'trunk_id', 'pattern')
        : this.#notFound(name, id);
    }
    const route = [method, resource, ...(id === undefined ? [] : [':id']), ...(action ? [action] : [])].join(' ');
    if (id === undefined) {
      switch (route) {
        case 'GET health':
          return this.#json(200, this.#health(true));
        case 'GET trunks':
          return this.#page([...this.#trunks.values()].map((t) => t.trunk), (t) => t.id, query);
        case 'GET dids': {
          const trunkId = query.get('trunk_id');
          const dids = [...this.#dids.values()].filter((d) => !trunkId || d.trunk_id === trunkId);
          return this.#page(dids, (d) => d.number, query);
        }
        case 'POST calls':
          return this.#dial(body as CallCreateRequest | undefined, headers, fault);
        default:
          return this.#notFound('route', `${method} ${path}`);
      }
    }
    const trunk = this.#trunks.get(id)?.trunk;
    const did = this.#dids.get(id);
    const call = this.#calls.get(id)?.call;
    switch (route) {
      case 'PUT trunks :id':
        return this.#putTrunk(id, body as TrunkConfig | undefined);
      case 'GET trunks :id':
        return trunk ? this.#json(200, trunk) : this.#notFound('trunk', id);
      case 'DELETE trunks :id': {
        if (!trunk) return this.#notFound('trunk', id);
        const count = [...this.#dids.values()].filter((d) => d.trunk_id === id).length;
        if (count > 0) return this.#error(409, 'conflict', { did_count: count });
        this.#trunks.delete(id);
        return this.#json(204, undefined);
      }
      case 'POST trunks :id check': {
        if (!trunk) return this.#notFound('trunk', id);
        trunk.state = 'up';
        const checked = { kind: 'options', result: 'ok', sip_status: 200, rtt_ms: 1, checked_at: this.#timestamp() };
        return this.#json(200, { trunk_id: id, ...checked, trunk_state: 'up' });
      }
      case 'PUT dids :id':
        return this.#putDid(id, body as DidConfig | undefined);
      case 'GET dids :id':
        return did ? this.#json(200, did) : this.#notFound('did', id);
      case 'DELETE dids :id':
        return this.#dids.delete(id) ? this.#json(204, undefined) : this.#notFound('did', id);
      case 'GET calls :id':
        return call ? this.#json(200, call) : this.#notFound('call', id);
      case 'DELETE calls :id':
        if (!call || call.state === 'ended') return this.#notFound('call', id);
        call.state = 'ending';
        return this.#json(202, call);
      default:
        return this.#notFound('route', `${method} ${path}`);
    }
  }

  #health(withToken: boolean): Health {
    const trunks = [...this.#trunks.values()].map(({ trunk }) => ({
      consumer: this.consumer,
      id: trunk.id,
      state: trunk.state,
      registration_state: trunk.registration.state,
      last_checked_at: null,
      active_channels: 0,
    }));
    return {
      status: this.draining ? 'draining' : 'ok',
      version: 'v0.0.0-fake',
      boot_id: this.bootId,
      started_at: this.#startedAt.toISOString(),
      draining: this.draining,
      drain: null,
      ...(withToken ? { consumer: this.consumer, trunks } : {}),
    };
  }

  #page<T>(all: T[], idOf: (item: T) => string, query: URLSearchParams): Reply {
    const limit = Number(query.get('limit') ?? 100);
    if (!Number.isInteger(limit) || limit < 1) return this.#invalid('limit', 'minimum');
    if (limit > 500) return this.#invalid('limit', 'maximum');
    const cursor = query.get('cursor') ?? '';
    const decoded = Buffer.from(cursor, 'base64url').toString();
    if (cursor !== '' && !decoded.startsWith(CURSOR_PREFIX)) return this.#invalid('cursor', 'invalid_cursor');
    const after = decoded.slice(CURSOR_PREFIX.length);
    const rest = all.filter((item) => idOf(item) > after).sort((a, b) => (idOf(a) < idOf(b) ? -1 : 1));
    const items = rest.slice(0, limit);
    const last = items.at(-1);
    const more = rest.length > limit && last !== undefined;
    const next_cursor = more ? Buffer.from(CURSOR_PREFIX + idOf(last)).toString('base64url') : null;
    return this.#json(200, { items, next_cursor });
  }

  /** Strictly increasing, so that two changes within a millisecond can be told apart. */
  #timestamp(): string {
    this.#lastTimestamp = Math.max(this.#lastTimestamp + 1, Date.now());
    return new Date(this.#lastTimestamp).toISOString();
  }

  #putTrunk(id: string, config: TrunkConfig | undefined): Reply {
    if (!TRUNK_ID.test(id)) return this.#invalid('trunk_id', 'pattern');
    const refused = this.#violation('TrunkPutRequest', config);
    if (refused || !config) return refused ?? this.#invalid('body', 'invalid');
    const { auth, register } = config;
    if (config.host.trim() !== config.host) return this.#invalid('host', 'pattern');
    if (isIP(config.host.replace(/^\[|\]$/g, '')) === 6) return this.#invalid('host', 'not_ipv4');
    const allowPrivate = this.#options.allowPrivateTrunkHosts ?? false;
    for (const [i, cidr] of (config.inbound_source_cidrs ?? []).entries()) {
      const problem = sourceProblem(cidr, allowPrivate);
      if (problem) return this.#invalid(`inbound_source_cidrs[${i}]`, problem);
    }
    const lookUp = (name: string) => this.dns.get(name) ?? (this.dns.has(name) ? null : ['203.0.113.10']);
    const addresses = resolveHost(config.host, lookUp, allowPrivate);
    if (typeof addresses === 'string') return this.#error(422, 'invalid_trunk_host', { host: config.host, problem: addresses });

    const old = this.#trunks.get(id);
    const now = this.#timestamp();
    const sources = config.inbound_source_cidrs?.length ? config.inbound_source_cidrs : undefined;
    const registers = register?.enabled ?? false;
    const settings = {
      id,
      consumer: this.consumer,
      host: config.host,
      port: config.port ?? 5060,
      transport: config.transport,
      resolved_addresses: [...addresses],
      auth: {
        mode: auth.mode,
        username: auth.username ?? null,
        realm: auth.realm || null,
        password_set: Boolean(auth.password),
      },
      register: {
        enabled: registers,
        expires_s: register?.expires_s ?? 3600,
        contact_user: register?.contact_user ?? auth.username ?? null,
      },
      number_format: config.number_format,
      country_code: config.country_code ?? '91',
      caller_id_header: config.caller_id_header,
      allowed_prefixes: config.allowed_prefixes ?? [],
      allowed_caller_ids: config.allowed_caller_ids ?? [],
      inbound_source_cidrs: sources ?? addresses.map((a) => `${a}/32`),
      max_channels: config.max_channels,
      cps: config.cps,
      codecs: config.codecs ?? ['pcma', 'pcmu'],
      options: { enabled: config.options?.enabled ?? true, interval_s: config.options?.interval_s ?? 30 },
    } satisfies Partial<Trunk>;
    // As the real edge: the settings with defaults, the password, and the addresses in their order.
    const key = canonicalJson([settings, auth.password ?? null]);
    if (old?.key === key) return this.#json(200, old.trunk);
    if (!old && this.#trunks.size >= (this.#options.maxTrunks ?? 50)) return this.#invalid('trunk_id', 'limit_reached');
    const trunk: Trunk = {
      ...settings,
      state: 'unknown',
      options_status: {
        last_checked_at: null,
        last_result: null,
        last_sip_status: null,
        consecutive_failures: 0,
        rtt_ms: null,
      },
      registration: {
        state: registers ? 'registering' : 'disabled',
        expires_at: null,
        last_sip_status: null,
        last_error: null,
      },
      active_channels: 0,
      created_at: old?.trunk.created_at ?? now,
      updated_at: now,
    };
    if (old) this.replacements++;
    this.#trunks.set(id, { trunk, config: structuredClone(config), key });
    return this.#json(old ? 200 : 201, trunk);
  }

  #putDid(number: string, config: DidConfig | undefined): Reply {
    if (!E164.test(number)) return this.#invalid('number', 'pattern');
    const refused = this.#violation('DidPutRequest', config);
    if (refused || !config) return refused ?? this.#invalid('body', 'invalid');
    const badUrl = this.#urlProblem('offer_url', config.offer_url, 'https');
    if (badUrl) return badUrl;
    if (!this.#trunks.has(config.trunk_id)) return this.#notFound('trunk', config.trunk_id);
    const { fallback_clip_id: clip } = config;
    if (clip !== undefined && !this.#options.clips?.includes(clip)) return this.#invalid('fallback_clip_id', 'unknown_clip');
    if (this.#foreignNumbers.has(number)) return this.#error(409, 'did_owned_by_other_consumer', { number });
    const old = this.#dids.get(number);
    if (!old && this.#dids.size >= (this.#options.maxDids ?? 10_000)) return this.#invalid('number', 'limit_reached');
    const now = this.#timestamp();
    const did: Did = {
      number,
      consumer: this.consumer,
      trunk_id: config.trunk_id,
      offer_url: config.offer_url ?? null,
      fallback_clip_id: config.fallback_clip_id ?? null,
      created_at: old?.created_at ?? now,
      updated_at: now,
    };
    this.#dids.set(number, did);
    return this.#json(old ? 200 : 201, did);
  }

  #dial(request: CallCreateRequest | undefined, headers: Record<string, string>, fault: Fault['kind'] | undefined): Reply {
    const idempotencyKey = headers['idempotency-key'];
    const expectedBootId = headers['x-gossip-expected-boot-id'];
    if (expectedBootId !== undefined && !BOOT_ID.test(expectedBootId)) return this.#invalid('X-Gossip-Expected-Boot-Id', 'pattern');
    if (idempotencyKey !== undefined && !/^[\x21-\x7e]{1,255}$/.test(idempotencyKey)) return this.#invalid('Idempotency-Key', 'pattern');
    const refused = this.#violation('CallCreateRequest', request);
    if (refused || !request) return refused ?? this.#invalid('body', 'invalid');
    // Before the key is looked up, also while the edge drains.
    if (expectedBootId !== undefined && expectedBootId !== this.bootId) {
      return this.#error(409, 'idempotency_conflict', { reason: 'boot_id_mismatch' });
    }
    const body = canonicalJson(request ?? null);
    const known = idempotencyKey === undefined ? undefined : this.#keys.get(idempotencyKey);
    if (known && known.body !== body) return this.#error(409, 'idempotency_conflict', { reason: 'body_mismatch' });
    if (known) return { ...known.reply, headers: { ...known.reply.headers, 'idempotent-replayed': 'true' } };

    const badUrl =
      this.#urlProblem('stream_url', request.stream_url, 'wss') ??
      Object.entries(request.callback_urls ?? {})
        .map(([event, url]) => this.#urlProblem(`callback_urls.${event}`, url, 'https'))
        .find((reply) => reply !== undefined);
    if (badUrl) return badUrl;
    const trunk = this.trunk(request.trunk_id);
    if (!trunk) return this.#notFound('trunk', request.trunk_id);
    const problem = dialProblem(request.to, request.from, trunk);
    if (problem?.code === 'invalid_request') return this.#invalid(problem.field, problem.problem);
    if (problem) return this.#error(403, problem.code, { number: request.to, allowed_prefixes: trunk.allowed_prefixes });
    if (this.draining) return this.#error(503, 'draining', {}, 30);
    if (fault === 'invite_not_sent') return this.#error(500, 'internal_error', { reason: 'invite_not_sent' });
    const call: Call = {
      id: newId('call'),
      consumer: this.consumer,
      direction: 'outbound',
      state: 'dialing',
      to: request.to,
      from: request.from,
      did: null,
      trunk_id: request.trunk_id,
      sip_call_id: randomBytes(8).toString('hex'),
      codec: null,
      sip_status: null,
      q850: null,
      status: null,
      reason: null,
      ended_by: null,
      answered: false,
      client_ref: request.client_ref ?? null,
      record: request.record ?? false,
      recording: null,
      timings: { created_at: new Date().toISOString(), ringing_at: null, answered_at: null, ended_at: null },
      ring_ms: null,
      talk_ms: null,
      duration_s: null,
    };
    this.#calls.set(call.id, { call, callbackUrl: request.callback_urls?.default, sequence: 0 });
    const reply = fault === 'invite_maybe_sent'
      ? this.#error(500, 'internal_error', { reason: 'invite_maybe_sent', call_id: call.id })
      : this.#json(201, call, { location: `/v1/calls/${call.id}` });
    if (idempotencyKey !== undefined) this.#keys.set(idempotencyKey, { body, reply });
    return reply;
  }
}

const ULID_ALPHABET = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';

/** A new id in the edge's format: the prefix, `_` and a ULID. */
export function newId(prefix: 'boot' | 'call' | 'evt'): string {
  let time = Date.now();
  let head = '';
  for (let i = 0; i < 10; i++) {
    head = ULID_ALPHABET.charAt(time % 32) + head;
    time = Math.floor(time / 32);
  }
  const tail = [...randomBytes(16)].map((b) => ULID_ALPHABET.charAt(b % 32)).join('');
  return `${prefix}_${head}${tail}`;
}

function parse(text: string): unknown {
  try {
    return text === '' ? undefined : JSON.parse(text);
  } catch {
    return undefined;
  }
}
