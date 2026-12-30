import { inspect } from 'node:util';
import { createServer } from 'node:http';
import type { AddressInfo } from 'node:net';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  type CallCreateRequest,
  GossipApiError,
  GossipClient,
  GossipConnectionError,
  type GossipClientOptions,
  GossipInputError,
  type GossipRepeatError,
  GossipResponseError,
  isGossipError,
} from '../src/index.js';
import { FakeEdge, newId } from '../src/testing/index.js';
import { BASE_URL, clientFor, failure, fixture, number, readApi, recordingLogger, trunk } from './support.js';

const dial: CallCreateRequest = {
  to: number(1),
  from: number(2),
  trunk_id: 'main',
  stream_url: 'wss://voice.example.com/media?token=stream-secret',
};

const BOOT = newId('boot');
/** An answer of the edge; without its boot id it would be one of a proxy. */
const answering = (status: number, body: string, headers: Record<string, string> = { 'x-gossip-boot-id': BOOT }): typeof fetch =>
  async () => new Response(status === 204 || status === 302 ? null : body, { status, headers });
const clientWith = (doFetch: typeof fetch, options: Partial<GossipClientOptions> = {}) =>
  new GossipClient({ baseUrl: BASE_URL, token: 'test-control-token', fetch: doFetch, ...options });

function setUp(options: Partial<GossipClientOptions> = {}) {
  const edge = new FakeEdge({ deliver: () => 204 });
  edge.setTrunk('main', trunk());
  return { edge, client: clientFor(edge, options) };
}

describe('resources', () => {
  it('puts, reads, lists and deletes trunks and numbers', async () => {
    const { edge, client } = setUp();
    const put = await client.trunks.put('b', trunk({ host: 'b.example.com' }));
    expect(put).toMatchObject({ created: true, bootId: edge.bootId, value: { id: 'b', port: 5060 } });
    expect((await client.trunks.put('b', trunk({ host: 'b.example.com' }))).created).toBe(false);
    expect(await client.trunks.get('b')).toEqual(put.value);
    expect((await client.trunks.check('b')).result).toBe('ok');
    expect((await client.dids.put(number(1), { trunk_id: 'b' })).value.offer_url).toBeNull();
    expect((await client.dids.get(number(1))).trunk_id).toBe('b');
    expect((await client.dids.list({ trunkId: 'main' })).items).toEqual([]);

    const conflict = await failure<GossipApiError>(client.trunks.delete('b'));
    expect(conflict).toMatchObject({ status: 409, code: 'conflict', retryable: true, details: { did_count: 1 } });
    await client.dids.delete(number(1));
    await client.trunks.delete('b');
    expect(edge.trunkIds).toEqual(['main']);
  });

  it('follows the pages of a list', async () => {
    const { edge, client } = setUp();
    for (let i = 0; i < 1_201; i++) edge.setDid(number(i), { trunk_id: 'main' });
    expect(await client.dids.listAll()).toHaveLength(1_201);
    expect(edge.log('GET')).toHaveLength(3);
    const first = await client.dids.list({ limit: 2 });
    const second = await client.dids.list({ limit: 2, cursor: first.next_cursor! });
    expect([...first.items, ...second.items].map((d) => d.number)).toEqual([0, 1, 2, 3].map(number));
  });

  it('does not follow a cursor that stands still', async () => {
    const client = clientWith(answering(200, '{"items":[],"next_cursor":"a"}'));
    expect(await failure(client.trunks.listAll())).toMatchObject({ code: 'malformed_response' });
  });

  it('does not follow cursors that go round in a circle', async () => {
    let requests = 0;
    const next: Record<string, string> = { a: 'b', b: 'c', c: 'a' };
    const client = clientWith(async (url) => {
      if (++requests > 50) throw new Error('still going');
      const cursor = new URL(String(url)).searchParams.get('cursor') ?? 'c';
      return new Response(JSON.stringify({ items: [], next_cursor: next[cursor] }));
    });
    expect(await failure(client.dids.listAll())).toMatchObject({ code: 'malformed_response' });
    expect(requests).toBe(4);
  });

  it('stops reading a body that is larger than any answer of the edge', async () => {
    let sent = 0;
    let cancelled = false;
    const megabyte = new Uint8Array(1024 * 1024).fill(0x20);
    const endless = new ReadableStream<Uint8Array>({
      pull(controller) {
        if (++sent > 100) controller.error(new Error('read too much'));
        else controller.enqueue(megabyte);
      },
      cancel: () => void (cancelled = true),
    });
    const error = await failure(clientWith(async () => new Response(endless)).trunks.list());
    expect(error).toMatchObject({ code: 'malformed_response', status: 200 });
    expect(sent).toBeLessThan(40);
    expect(cancelled).toBe(true);
  });

  it('reads characters that are split between two chunks', async () => {
    const bytes = new TextEncoder().encode(JSON.stringify({ items: [], next_cursor: 'é€😀' }));
    const body = () =>
      new ReadableStream<Uint8Array>({
        start(controller) {
          for (const byte of bytes) controller.enqueue(Uint8Array.of(byte));
          controller.close();
        },
      });
    expect((await clientWith(async () => new Response(body())).trunks.list()).next_cursor).toBe('é€😀');
  });

  it('accepts the response fixtures of the contract', async () => {
    const body = (name: string) => JSON.stringify(fixture(name));
    const id = newId('call');
    await clientWith(answering(200, body('call-get-response-ended'))).calls.get(id);
    await clientWith(answering(202, body('call-recording-start-response'))).calls.startRecording(id);
    await clientWith(answering(200, body('trunk-list-response'))).trunks.list();
    await clientWith(answering(200, body('trunk-put-response'))).trunks.get('a');
    await clientWith(answering(200, body('trunk-check-response'))).trunks.check('a');
    await clientWith(answering(200, body('did-list-response'))).dids.list();
    await clientWith(answering(200, body('did-put-response'))).dids.get(number(1));
    for (const name of ['consumer', 'draining', 'public']) {
      await clientWith(answering(200, body(`health-response-${name}`))).health();
    }
  });

  it('sends token, agent and trace headers and nothing else of the trace hook', async () => {
    const { edge, client } = setUp({
      token: async () => 'test-control-token',
      traceHeaders: () => ({ traceparent: '00-a-b-01', authorization: 'Bearer other', tracestate: undefined }),
    });
    await client.health();
    const { headers } = edge.requests[0]!;
    expect(headers).toMatchObject({ authorization: 'Bearer test-control-token', traceparent: '00-a-b-01' });
    expect(headers['user-agent']).toMatch(/^gossip-sdk-node\/\d/);
    expect(headers).not.toHaveProperty('tracestate');
  });

  it('works when the trace hook, a metrics hook or an observer throws', async () => {
    const boom = () => {
      throw new Error('boom');
    };
    const { client } = setUp({ traceHeaders: boom, onRequest: boom });
    client.observe({ onBootId: boom });
    expect((await client.health()).status).toBe('ok');
  });

  it('reports every request for metrics', async () => {
    const seen: unknown[] = [];
    const { edge, client } = setUp({ onRequest: (info) => seen.push(info) });
    await client.health();
    await failure(client.trunks.get('nope'));
    edge.down();
    await failure(client.health());
    expect(seen).toMatchObject([
      { operation: 'getHealth', status: 200, result: 'ok', bootId: edge.bootId },
      { operation: 'getTrunk', status: 404, result: 'not_found' },
      { operation: 'getHealth', status: undefined, result: 'connect_failed' },
    ]);
  });

  it('refuses bad arguments before sending', async () => {
    const { edge, client } = setUp();
    const inputs = [
      client.calls.get('../trunks/main'),
      client.trunks.get('a/b'),
      client.dids.put('9180555', { trunk_id: 'main' }),
      client.calls.create(dial, { idempotencyKey: 'has space' }),
    ];
    for (const work of inputs) expect(await failure(work)).toBeInstanceOf(GossipInputError);
    expect(edge.requests).toEqual([]);
    for (const baseUrl of ['edge:8080', 'ftp://x', 'http://user:pw@x', 'http://x/?a=1']) {
      expect(() => new GossipClient({ baseUrl, token: 'a' })).toThrow(GossipInputError);
    }
    expect(() => new GossipClient({ baseUrl: BASE_URL, token: 'a\nb' })).toThrow(GossipInputError);
  });

  it('returns the recording URL without following it', async () => {
    const url = 'https://bucket.example.com/r.wav?X-Amz-Signature=abc';
    const seen: string[] = [];
    const client = clientWith(async (input) => {
      seen.push(String(input));
      return new Response(null, { status: 302, headers: { location: url } });
    });
    expect(await client.calls.recordingUrl(newId('call'))).toBe(url);
    expect(seen).toHaveLength(1);
  });
});

describe('errors', () => {
  const errorFixtures = (JSON.parse(readApi('fixtures/index.json')) as { fixtures: { fixture: string; http_status?: number }[] }).fixtures
    .filter((f) => f.fixture.startsWith('error-'))
    .map((f) => [f.fixture, f.http_status ?? 500] as const);

  it.each(errorFixtures)('%s becomes a typed error', async (file, status) => {
    const body = JSON.parse(readApi(`fixtures/${file}`)) as { error: { code: string; retry_after_s?: number | null } };
    const client = clientWith(answering(status, JSON.stringify(body)));
    const error = await failure<GossipApiError>(client.calls.create(dial, { recover: false }));
    expect(error).toBeInstanceOf(GossipApiError);
    expect(error).toMatchObject({ status, code: body.error.code, operation: 'createCall' });
    if (body.error.retry_after_s) expect(error.retryAfterMs).toBe(body.error.retry_after_s * 1000);
    const permanent = [400, 401, 403, 404, 422, 501].includes(status) || ['auth_rejected', 'refused'].includes(error.code);
    if (permanent && error.code !== 'invalid_trunk_host') expect(error.retryable).toBe(false);
  });

  it('treats a code it does not know like its status class', async () => {
    const answer = (status: number) =>
      failure(clientWith(answering(status, '{"error":{"code":"brand_new","message":"m"}}')).health());
    expect(await answer(503)).toMatchObject({ code: 'brand_new', retryable: true });
    expect(await answer(422)).toMatchObject({ code: 'brand_new', retryable: false });
  });

  it('tells "never sent" from "may have been done"', async () => {
    const { edge, client } = setUp({ timeoutMs: 20, dialTimeoutMs: 20 });
    const kinds = { refuse: 'not_sent', hang: 'unknown', lose_response: 'unknown' } as const;
    for (const [kind, outcome] of Object.entries(kinds)) {
      edge.fail({ kind: kind as keyof typeof kinds });
      const error = await failure(client.calls.create(dial, { recover: false }));
      expect(error).toBeInstanceOf(GossipConnectionError);
      expect(error.outcome).toBe(outcome);
      // A dial that may have gone out is not for the application to repeat blindly.
      expect(error.retryable).toBe(outcome === 'not_sent');
      expect(error.callbacksWillFollow).toBe(outcome === 'unknown' ? 'unknown' : false);
    }
    edge.fail({ kind: 'hang' });
    expect(await failure(client.health())).toMatchObject({ code: 'timeout', retryable: true, callbacksWillFollow: false });
  });

  it('counts as never sent only when that is true of every address of the host', async () => {
    const refused = Object.assign(new Error('a'), { code: 'ECONNREFUSED', syscall: 'connect' });
    const reset = Object.assign(new Error('b'), { code: 'ECONNRESET', syscall: 'read' });
    const outcome = async (...errors: Error[]) => {
      const cause = new AggregateError(errors);
      const client = clientWith(async () => Promise.reject(new TypeError('fetch failed', { cause })));
      return (await failure(client.calls.create(dial))).outcome;
    };
    expect(await outcome(refused, refused)).toBe('not_sent');
    expect(await outcome(refused, reset)).toBe('unknown');
    expect(await outcome(reset, refused)).toBe('unknown');
  });

  it('honours an AbortSignal before and during a request', async () => {
    const { edge, client } = setUp();
    expect(await failure(client.health({ signal: AbortSignal.abort() }))).toMatchObject({ code: 'aborted', outcome: 'not_sent' });
    expect(edge.requests).toHaveLength(0);
    const controller = new AbortController();
    edge.fail({ kind: 'hang' });
    const pending = failure(client.health({ signal: controller.signal }));
    await vi.waitFor(() => expect(edge.requests).toHaveLength(1));
    controller.abort();
    expect(await pending).toMatchObject({ code: 'aborted', outcome: 'unknown' });
  });

  it('refuses redirects, so the token goes nowhere else', async () => {
    const asked: string[] = [];
    const client = clientWith(async (input, init) => {
      asked.push(String(input));
      expect(init?.redirect).toBe('manual');
      return new Response(null, { status: 307, headers: { location: 'https://evil.example.com/' } });
    });
    expect(await failure(client.health())).toMatchObject({ code: 'unexpected_redirect' });
    expect(asked).toHaveLength(1);
  });

  it.each([
    ['HTML from a proxy', 502, '<html>Bad gateway</html>', true],
    ['an empty body', 200, '', true],
    ['JSON cut short', 200, '{"status":"ok"', true],
    ['another shape', 200, '{"status":"ok"}', true],
    ['an error without a code', 404, '{"message":"no"}', false],
  ])('calls %s a malformed response', async (_name, status, body, retryable) => {
    const error = await failure(clientWith(answering(status, body)).health());
    expect(error).toBeInstanceOf(GossipResponseError);
    expect(error).toMatchObject({ code: 'malformed_response', status, retryable });
    if (body) expect(inspect(error)).not.toContain(body);
  });

  it('is recognised across two copies of the package', async () => {
    const { client } = setUp();
    const error = await failure(client.trunks.get('nope'));
    expect(isGossipError(error)).toBe(true);
    expect(isGossipError(new Error('x'))).toBe(false);
    expect(isGossipError(null)).toBe(false);
  });
});

describe('secrets', () => {
  const secrets = ['test-control-token', 'pw-one-secret', 'stream-secret', 'voice.example.com', number(1), number(2)];
  const expectClean = (value: unknown) => {
    const shown = [inspect(value, { depth: 10, showHidden: true }), JSON.stringify(value), String(value)].join('\n');
    for (const secret of secrets) expect(shown).not.toContain(secret);
  };

  it('are not shown by printing or serialising the client', () => {
    const { client } = setUp();
    // `edge.fetch` closes over the edge; an application passes its own.
    expectClean(clientWith(answering(200, '{}')));
    expect(JSON.stringify(client)).not.toContain('edge.example.com');
  });

  it('are not in errors or logs, whatever goes wrong', async () => {
    const logger = recordingLogger();
    const { edge, client } = setUp({ logger, timeoutMs: 20, dialTimeoutMs: 20 });
    const echo = `bad ${number(1)} ${dial.stream_url}`;
    const leaky = JSON.stringify({ error: { code: 'invalid_request', message: echo, details: { value: number(1), url: dial.stream_url } } });
    const faults = [
      { kind: 'answer', status: 400, body: leaky },
      { kind: 'answer', status: 500, body: echo },
      { kind: 'refuse' },
      { kind: 'hang' },
      { kind: 'lose_response' },
    ] as const;
    const works = [
      () => client.calls.create(dial, { recover: false }),
      () => client.dids.put(number(1), { trunk_id: 'main', offer_url: dial.stream_url }),
      () => client.trunks.put('main', trunk()),
    ];
    for (const fault of faults) {
      for (const work of works) {
        edge.fail(fault);
        expectClean(await failure(work()));
      }
    }
    expect(logger.lines.length).toBeGreaterThan(0);
    expectClean(logger.lines);
  });
});

describe('boot id', () => {
  it('reports a restart once, whichever request saw it', async () => {
    const changes: string[][] = [];
    const { edge, client } = setUp({ onBootIdChange: (a, b) => changes.push([a, b]) });
    expect(client.bootId).toBeUndefined();
    await client.health();
    const first = edge.bootId;
    const second = edge.restart();
    // An error answer carries the header, too.
    await failure(client.trunks.get('main'));
    await client.health();
    expect(client.bootId).toBe(second);
    expect(changes).toEqual([[first, second]]);
  });

  it('is not fooled by the later of two requests either, when the old process answers it', async () => {
    const [older, newer] = [newId('boot'), newId('boot')];
    const answers: ((bootId: string) => void)[] = [];
    const slow = clientWith(
      () => new Promise((resolve) => answers.push((id) => resolve(new Response(null, { status: 204, headers: { 'x-gossip-boot-id': id } })))),
    );
    const first = slow.dids.delete(number(1));
    const second = slow.dids.delete(number(2));
    await vi.waitFor(() => expect(answers).toHaveLength(2));
    answers[0]!(older);
    await first;
    const third = slow.dids.delete(number(3));
    const fourth = slow.dids.delete(number(4));
    await vi.waitFor(() => expect(answers).toHaveLength(4));
    answers[2]!(newer);
    await third;
    answers[3]!(older);
    answers[1]!(older);
    await Promise.all([second, fourth]);
    expect(slow.bootId).toBe(newer);
  });

  it('is not fooled by a slow answer of the old process', async () => {
    const changes: string[][] = [];
    const { edge } = setUp();
    const old = edge.bootId;
    let release = () => {};
    let hold = true;
    const client = clientFor(edge, {
      onBootIdChange: (a, b) => changes.push([a, b]),
      fetch: async (input, init) => {
        const answer = await edge.fetch(input, init);
        if (hold) {
          hold = false;
          await new Promise<void>((r) => (release = r));
        }
        return answer;
      },
    });
    const late = client.health();
    await vi.waitFor(() => expect(hold).toBe(false));
    const now = edge.restart();
    await client.health();
    release();
    expect((await late).boot_id).toBe(old);
    expect(client.bootId).toBe(now);
    expect(changes).toEqual([]);
  });
});

describe('dialling', () => {
  beforeEach(() => void vi.useFakeTimers());
  afterEach(() => void vi.useRealTimers());

  async function ready() {
    const context = setUp();
    await context.client.health();
    return context;
  }
  const settle = async <T>(work: Promise<T>): Promise<T> => {
    work.catch(() => {});
    await vi.runAllTimersAsync();
    return work;
  };

  it.each([
    [409, 'idempotency_conflict', { reason: 'in_progress' }],
    [409, 'idempotency_conflict', { reason: 'body_mismatch' }],
    [409, 'idempotency_conflict', {}],
  ])('%i %s %o: an earlier dial has the key, and it may be ringing', async (status, code, details) => {
    const { edge, client } = await ready();
    edge.fail({ method: 'POST', kind: 'answer', status, code: code as 'idempotency_conflict', details });
    expect(await failure(client.calls.create(dial, { idempotencyKey: 'attempt-1' }))).toMatchObject({
      code,
      outcome: 'unknown',
      callbacksWillFollow: 'unknown',
      retryable: false,
      newKeyRequired: false,
      // Asking again with this very request makes sense only when the key belongs to it.
      bootIdBeforeDial: 'reason' in details && details.reason === 'in_progress' ? edge.bootId : undefined,
    });
  });

  it.each(['acct7:s3/cr@t9@sip.carrier.example.com', 'acct7:s3cr@[::1]:5060', 'acct7@sip.carrier.example.com'])(
    'hides the credentials of a host that was written as %s',
    async (host) => {
      const details = { host, problem: 'invalid_host' };
      const body = JSON.stringify({ error: { code: 'invalid_trunk_host', message: `no such host: ${host}`, details } });
      const error = await failure<GossipApiError>(clientWith(answering(422, body)).trunks.put('main', trunk({ host })));
      expect(error.details).toEqual({ host: `[hidden]@${host.slice(host.lastIndexOf('@') + 1)}`, problem: 'invalid_host' });
      expect(inspect(error) + JSON.stringify(error)).not.toMatch(/acct7|s3|t9/);
    },
  );

  it('two dials with one key at the same time: the second learns what became of the first', async () => {
    const { edge, client } = await ready();
    const { call } = await client.calls.create(dial, { idempotencyKey: 'attempt-1' });
    const details = { reason: 'in_progress' };
    edge.fail({ method: 'POST', kind: 'answer', status: 409, code: 'idempotency_conflict', details, retryAfterS: 1 });
    const error = await failure(client.calls.create(dial, { idempotencyKey: 'attempt-1' }));
    const found = await client.calls.create(dial, { idempotencyKey: 'attempt-1', expectedBootId: error.bootIdBeforeDial! });
    expect(found).toMatchObject({ replayed: true, call: { id: call.id } });
  });

  it.each([
    [400, 'invalid_request'],
    [403, 'destination_not_allowed'],
    [404, 'not_found'],
    [429, 'quota_exceeded'],
    [429, 'rate_limited'],
    [502, 'refused'],
    [503, 'capacity_exceeded'],
    [504, 'upstream_timeout'],
  ])('%i %s without the boot id of the edge is an answer of something else, and proves nothing', async (status, code) => {
    const { edge } = await ready();
    const body = JSON.stringify({ error: { code, message: 'from a proxy', retry_after_s: null, details: {} } });
    let posts = 0;
    const client = clientFor(edge, {
      fetch: async (url, init) => {
        const answer = await edge.fetch(url, init);
        // The edge has dialled; the gateway in front of it was too impatient to hear.
        return init?.method === 'POST' && ++posts === 1 ? new Response(body, { status }) : answer;
      },
    });
    await client.health();
    const lost = await failure(client.calls.create(dial, { idempotencyKey: 'attempt-1', recover: false }));
    expect(lost).toMatchObject({ code, outcome: 'unknown', callbacksWillFollow: 'unknown', retryable: false, newKeyRequired: false });
    expect(edge.callIds).toHaveLength(1);
    // With the boot id known, the client asks by itself.
    posts = 0;
    const found = await settle(client.calls.create(dial, { idempotencyKey: 'attempt-2' }));
    expect(found.replayed).toBe(true);
    expect(edge.callIds).toHaveLength(2);
  });

  it('a redirect of a dial proves nothing either', async () => {
    const client = clientWith(answering(302, '', { location: 'https://login.example.com/' }));
    expect(await failure(client.calls.create(dial))).toMatchObject({ code: 'unexpected_redirect', outcome: 'unknown', retryable: false });
  });

  it('a proxy that refuses the repeat is not asked for ever', async () => {
    const { edge } = await ready();
    let posts = 0;
    const client = clientFor(edge, {
      fetch: async (url, init) => {
        if (init?.method !== 'POST') return edge.fetch(url, init);
        if (++posts === 1) await edge.fetch(url, init);
        return new Response('{"error":{"code":"forbidden","message":"m"}}', { status: 403 });
      },
    });
    await client.health();
    expect(await settle(failure(client.calls.create(dial)))).toMatchObject({ outcome: 'unknown', bootIdBeforeDial: edge.bootId });
    expect(posts).toBe(2);
  });

  it.each(['<html>', '{"error":{"code":"draining","message":"m"}}'])('a gateway that answers a repeat with 503 %s is asked again', async (body) => {
    const { edge } = await ready();
    let posts = 0;
    const client = clientFor(edge, {
      fetch: async (url, init) => {
        if (init?.method !== 'POST') return edge.fetch(url, init);
        posts++;
        if (posts === 2) return new Response(body, { status: 503 });
        const answer = await edge.fetch(url, init);
        if (posts === 1) throw new TypeError('fetch failed');
        return answer;
      },
    });
    await client.health();
    expect(await settle(client.calls.create(dial))).toMatchObject({ replayed: true, call: { id: edge.callIds[0] } });
    expect(posts).toBe(3);
  });

  it('names the boot id with every repeat, and only then', async () => {
    const { edge, client } = await ready();
    edge.fail({ method: 'POST', kind: 'lose_response' });
    edge.fail({ method: 'POST', kind: 'hang' });
    await settle(client.calls.create(dial, { idempotencyKey: 'attempt-1' }));
    await client.calls.create(dial, { idempotencyKey: 'attempt-1', expectedBootId: edge.bootId });
    const sent = edge.requests.filter((r) => r.method === 'POST').map((r) => r.headers['x-gossip-expected-boot-id']);
    expect(sent).toEqual([undefined, edge.bootId, edge.bootId, edge.bootId]);
  });

  it.each([true, false])('an edge that restarts between the check and the repeat does not dial again (asked by the application: %s)', async (asked) => {
    const { edge, client } = await ready();
    const before = edge.bootId;
    if (asked) await client.calls.create(dial, { idempotencyKey: 'attempt-1' });
    else edge.fail({ method: 'POST', kind: 'lose_response' });
    let posts = 0;
    edge.onRequest = (r) => {
      if (r.method !== 'POST' || ++posts !== (asked ? 1 : 2)) return;
      edge.restart();
      edge.setTrunk('main', trunk());
    };
    const options = { idempotencyKey: 'attempt-1', ...(asked ? { expectedBootId: before } : {}) };
    const error = await settle(failure(client.calls.create(dial, options)));
    expect(edge.callIds).toEqual([]);
    expect(error).toMatchObject({ code: asked ? 'boot_changed' : 'connection_lost', outcome: 'unknown', bootIdBeforeDial: undefined });
    if (asked) expect(error.bootId).toBe(edge.bootId);
    expect(client.bootId).toBe(edge.bootId);
  });

  it.each([
    [404, 'not_found', { resource: 'trunk' }],
    [503, 'draining', {}],
  ] as const)('an older edge that restarts there and answers %i %s has not refused the first request', async (status, code, details) => {
    const { edge } = await ready();
    const before = edge.bootId;
    edge.fail({ method: 'POST', kind: 'lose_response' });
    const client = clientFor(edge, {
      fetch: async (url, init) => {
        const headers = new Headers(init?.headers);
        if (!headers.has('x-gossip-expected-boot-id')) return edge.fetch(url, init);
        headers.delete('x-gossip-expected-boot-id'); // which this edge does not know
        edge.restart();
        edge.fail({ method: 'POST', kind: 'answer', status, code, details });
        return edge.fetch(url, { ...init, headers });
      },
    });
    await client.health();
    expect(await settle(failure(client.calls.create(dial, { idempotencyKey: 'attempt-1' })))).toMatchObject({
      code: 'connection_lost',
      outcome: 'unknown',
      bootIdBeforeDial: undefined,
    });
    // The same for the application's own question.
    await client.health();
    const asked = client.calls.create(dial, { idempotencyKey: 'attempt-1', expectedBootId: edge.bootId });
    expect(await settle(failure(asked))).toMatchObject({ code: 'boot_changed', outcome: 'unknown', bootId: edge.bootId });
    expect(edge.bootId).not.toBe(before);
  });

  it('a 500 after which the phone may ring names the call, and asking again is safe', async () => {
    const { edge, client } = await ready();
    edge.fail({ method: 'POST', kind: 'invite_maybe_sent' });
    const error = await failure<GossipApiError>(client.calls.create(dial, { idempotencyKey: 'attempt-1' }));
    const callId = edge.callIds[0]!;
    expect(error).toMatchObject({
      code: 'internal_error',
      outcome: 'unknown',
      callbacksWillFollow: 'unknown',
      retryable: false,
      callId,
      bootIdBeforeDial: edge.bootId,
    });
    expect((await client.calls.get(callId)).id).toBe(callId);
    expect(await client.calls.hangup(callId)).toEqual({ ended: false });
    // The edge keeps this answer under the key.
    const again = await failure(client.calls.create(dial, { idempotencyKey: 'attempt-1', expectedBootId: error.bootIdBeforeDial! }));
    expect(again).toMatchObject({ code: 'internal_error', outcome: 'unknown', callId, bootIdBeforeDial: edge.bootId });
    expect(edge.callIds).toEqual([callId]);
  });

  const notSent = { method: 'POST', kind: 'invite_not_sent' } as const;

  it('a 500 before the INVITE is a refusal: nobody was called, and the same key may dial', async () => {
    const { edge, client } = await ready();
    edge.fail(notSent);
    const error = await failure<GossipApiError>(client.calls.create(dial, { idempotencyKey: 'attempt-1' }));
    expect(error).toMatchObject({
      code: 'internal_error',
      outcome: 'refused',
      callbacksWillFollow: false,
      retryable: true,
      newKeyRequired: false,
      callId: undefined,
      bootIdBeforeDial: undefined,
    });
    expect((await client.calls.create(dial, { idempotencyKey: 'attempt-1' })).replayed).toBe(false);
    expect(edge.callIds).toHaveLength(1);
  });

  it('the same as the answer to a repeat: the first request found the key free, too', async () => {
    const { edge, client } = await ready();
    edge.fail({ method: 'POST', kind: 'refuse' });
    edge.fail(notSent);
    const asked = client.calls.create(dial, { idempotencyKey: 'attempt-1', expectedBootId: edge.bootId });
    expect(await settle(failure(asked))).toMatchObject({ code: 'internal_error', outcome: 'refused', bootIdBeforeDial: undefined });
  });

  it('but not when an older edge restarted before it said so', async () => {
    const { edge, client } = await ready();
    const before = edge.bootId;
    edge.restart();
    edge.fail({ method: 'POST', kind: 'answer', status: 500, code: 'internal_error', details: { reason: 'invite_not_sent' } });
    // Its health answer was the old one; the answer to the dial names the new process.
    edge.fail({ path: /health/, kind: 'answer', status: 200, body: JSON.stringify({ ...(await client.health()), boot_id: before }) });
    const asked = client.calls.create(dial, { idempotencyKey: 'attempt-1', expectedBootId: before });
    expect(await settle(failure(asked))).toMatchObject({ code: 'boot_changed', outcome: 'unknown' });
  });

  it.each([{}, { reason: 'something_new' }])('a 500 of a dial with details %j stays unknown', async (details) => {
    const { edge, client } = await ready();
    edge.fail({ method: 'POST', kind: 'answer', status: 500, code: 'internal_error', details });
    expect(await settle(failure(client.calls.create(dial)))).toMatchObject({
      outcome: 'unknown',
      callbacksWillFollow: 'unknown',
      retryable: false,
      bootIdBeforeDial: undefined,
    });
  });

  it('a 500 after the INVITE that names no call: unknown, and there may be nothing to wait for', async () => {
    const { edge, client } = await ready();
    edge.fail({ method: 'POST', kind: 'answer', status: 500, code: 'internal_error', details: { reason: 'invite_maybe_sent' } });
    expect(await failure(client.calls.create(dial))).toMatchObject({
      outcome: 'unknown',
      callbacksWillFollow: 'unknown',
      callId: undefined,
      bootIdBeforeDial: edge.bootId,
    });
  });

  it('the same when the answer to it is lost and asked for', async () => {
    const { edge } = await ready();
    edge.fail({ method: 'POST', kind: 'invite_maybe_sent' });
    let posts = 0;
    const client = clientFor(edge, {
      fetch: async (url, init) => {
        const answer = await edge.fetch(url, init);
        if (init?.method === 'POST' && ++posts === 1) throw new TypeError('fetch failed');
        return answer;
      },
    });
    await client.health();
    const error = await settle(failure(client.calls.create(dial)));
    expect(error).toMatchObject({ code: 'internal_error', callId: edge.callIds[0], bootIdBeforeDial: edge.bootId });
  });

  it.each([300, 2_000, 7_000])('spends recoverMs: %i on asking again, and no more', async (recoverMs) => {
    const { edge, client } = await ready();
    edge.fail({ method: 'POST', kind: 'lose_response' });
    edge.fail({ kind: 'hang', times: Infinity });
    const started = Date.now();
    expect(await settle(failure(client.calls.create(dial, { recoverMs })))).toMatchObject({ outcome: 'unknown', bootIdBeforeDial: edge.bootId });
    expect(Date.now() - started).toBe(recoverMs);
  });

  it('returns the call, the key and the boot id to keep with it', async () => {
    const { edge, client } = await ready();
    const result = await client.calls.create(dial);
    expect(result).toMatchObject({ replayed: false, bootId: edge.bootId, call: { to: dial.to, state: 'dialing' } });
    expect(result.idempotencyKey).toMatch(/^[0-9a-f-]{36}$/);
    const again = await client.calls.create(dial, { idempotencyKey: result.idempotencyKey });
    expect(again).toMatchObject({ replayed: true, call: { id: result.call.id } });
  });

  it.each(['lose_response', 'hang'] as const)('asks again with the same key after %s, and rings once', async (kind) => {
    const { edge, client } = await ready();
    edge.fail({ method: 'POST', kind });
    const result = await settle(client.calls.create(dial));
    expect(edge.callIds).toEqual([result.call.id]);
    expect(result.replayed).toBe(kind === 'lose_response');
    const posts = edge.requests.filter((r) => r.method === 'POST');
    expect(posts).toHaveLength(2);
    expect(new Set(posts.map((r) => r.headers['idempotency-key'])).size).toBe(1);
  });

  it('never dials again on another edge process', async () => {
    const { edge, client } = await ready();
    edge.fail({ method: 'POST', kind: 'lose_response' });
    let restarted = false;
    edge.onRequest = (r) => {
      if (r.path === '/v1/health' && !restarted) {
        restarted = true;
        edge.restart();
        edge.setTrunk('main', trunk());
      }
    };
    const error = await settle(failure(client.calls.create(dial)));
    expect(error).toMatchObject({ outcome: 'unknown', callbacksWillFollow: 'unknown', code: 'connection_lost' });
    expect(edge.callIds).toEqual([]);
    expect(edge.log('POST')).toHaveLength(1);
  });

  it('does not ask again when it cannot know the boot id from before', async () => {
    const { edge, client } = setUp();
    edge.fail({ method: 'POST', kind: 'lose_response' });
    expect((await failure(client.calls.create(dial))).outcome).toBe('unknown');
    expect(edge.log()).toEqual(['POST /v1/calls']);
  });

  it('gives up on an edge that stays away, with the first error', async () => {
    const { edge, client } = await ready();
    edge.fail({ method: 'POST', kind: 'lose_response' });
    edge.onRequest = (r) => void (r.method === 'POST' && edge.down());
    const started = Date.now();
    const error = await settle(failure(client.calls.create(dial)));
    expect(error).toMatchObject({ code: 'connection_lost', operation: 'createCall', outcome: 'unknown' });
    expect(Date.now() - started).toBeLessThanOrEqual(15_000);
  });

  it('waits while the first attempt is still in progress', async () => {
    const { edge, client } = await ready();
    edge.fail({ method: 'POST', kind: 'lose_response' });
    const inProgress = { kind: 'answer', status: 409, code: 'idempotency_conflict', details: { reason: 'in_progress' }, retryAfterS: 1 } as const;
    edge.fail({ method: 'POST', times: 2, ...inProgress });
    expect((await settle(client.calls.create(dial))).replayed).toBe(true);
    expect(edge.log('POST')).toHaveLength(4);
  });

  it('passes a refusal on that the edge gives to the repeated question', async () => {
    const { edge, client } = await ready();
    edge.fail({ method: 'POST', kind: 'lose_response' });
    edge.fail({ method: 'POST', kind: 'answer', status: 502, code: 'refused' });
    expect(await settle(failure(client.calls.create(dial)))).toMatchObject({
      code: 'refused',
      outcome: 'refused',
      callbacksWillFollow: false,
      newKeyRequired: true,
    });
  });

  it('does not ask again after a 500: the edge has dropped the key, although the INVITE may be out', async () => {
    const { edge, client } = await ready();
    edge.fail({ method: 'POST', kind: 'answer', status: 500, code: 'internal_error' });
    const error = await settle(failure(client.calls.create(dial)));
    expect(edge.log('POST')).toHaveLength(1);
    expect(error).toMatchObject({
      code: 'internal_error',
      outcome: 'unknown',
      callbacksWillFollow: 'unknown',
      retryable: false,
      bootIdBeforeDial: undefined,
    });
  });

  it.each([
    [401, 'unauthorized', {}],
    [429, 'rate_limited', { reason: 'auth_failures' }],
    [409, 'idempotency_conflict', { reason: 'body_mismatch' }],
    [404, 'not_found', { resource: 'route' }],
    [400, 'invalid_request', { field: 'body', problem: 'too_large_or_unreadable' }],
    [418, 'a_code_from_the_future' as 'refused', {}],
  ] as const)('a repeat answered with %i %s says nothing about the call', async (status, code, details) => {
    const { edge, client } = await ready();
    edge.fail({ method: 'POST', kind: 'lose_response' });
    edge.fail({ method: 'POST', kind: 'answer', status, code, details, times: 99 });
    const idempotencyKey = 'attempt-1';
    const error = await settle(failure(client.calls.create(dial, { idempotencyKey })));
    expect(error).toMatchObject({ code: 'connection_lost', outcome: 'unknown', callbacksWillFollow: 'unknown', bootIdBeforeDial: edge.bootId });
    expect(edge.log('POST')).toHaveLength(2);
    // The call is up, and the same question finds it once the trouble is over.
    edge.clearFaults();
    const found = await client.calls.create(dial, { idempotencyKey, expectedBootId: error.bootIdBeforeDial! });
    expect(edge.callIds).toEqual([found.call.id]);
  });

  it('a repeat answered with a redirect, or a 500, does not count either', async () => {
    const { edge } = await ready();
    for (const [answer, bootIdBeforeDial] of [
      [new Response(null, { status: 302, headers: { location: 'http://login.example.com' } }), edge.bootId],
      [new Response('{"error":{"code":"internal_error","message":"m"}}', { status: 500, headers: { 'x-gossip-boot-id': edge.bootId } }), undefined],
    ] as const) {
      let posts = 0;
      const client = clientFor(edge, {
        fetch: async (url, init) => {
          if (init?.method !== 'POST') return edge.fetch(url, init);
          if (++posts === 1) throw new TypeError('fetch failed');
          return answer;
        },
      });
      await client.health();
      expect(await settle(failure(client.calls.create(dial)))).toMatchObject({ code: 'connection_lost', outcome: 'unknown', bootIdBeforeDial });
      expect(posts).toBe(2);
    }
  });

  it.each([
    [400, 'invalid_request', { field: 'from', problem: 'caller_id_not_allowed' }],
    [404, 'not_found', { resource: 'trunk' }],
    [429, 'quota_exceeded', { limit: 'consumer_cps' }],
    [429, 'rate_limited', { call_status: 'rejected' }],
    [503, 'draining', {}],
  ] as const)('a repeat refused with %i %s after the key lookup proves that there is no call', async (status, code, details) => {
    const { edge, client } = await ready();
    edge.fail({ method: 'POST', kind: 'hang' });
    edge.fail({ method: 'POST', kind: 'answer', status, code, details });
    expect(await settle(failure(client.calls.create(dial)))).toMatchObject({ code, outcome: 'refused', callbacksWillFollow: false });
  });

  describe('repeated by the application', () => {
    /** A dial whose answer is lost, with the call up on the edge. */
    async function lost() {
      const context = await ready();
      context.edge.fail({ method: 'POST', kind: 'lose_response' });
      const error = await failure(context.client.calls.create(dial, { idempotencyKey: 'attempt-1', recover: false }));
      expect(error.bootIdBeforeDial).toBe(context.edge.bootId);
      return { ...context, options: { idempotencyKey: 'attempt-1', expectedBootId: error.bootIdBeforeDial! } };
    }

    it('finds the call, also from another process', async () => {
      const { edge, options } = await lost();
      const result = await clientFor(edge).calls.create(dial, options);
      expect(result).toMatchObject({ replayed: true, call: { id: edge.callIds[0] } });
      expect(edge.callIds).toHaveLength(1);
    });

    it('sends nothing to an edge that restarted, though the client has not noticed', async () => {
      const { edge, client, options } = await lost();
      edge.restart();
      edge.setTrunk('main', trunk());
      expect(client.bootId).toBe(options.expectedBootId);
      const error = await failure<GossipRepeatError>(client.calls.create(dial, options));
      expect(error).toMatchObject({
        name: 'GossipRepeatError',
        code: 'boot_changed',
        outcome: 'unknown',
        callbacksWillFollow: 'unknown',
        retryable: false,
        bootId: edge.bootId,
        bootIdBeforeDial: undefined,
      });
      expect(edge.log('POST')).toHaveLength(1);
      expect(edge.callIds).toEqual([]);
    });

    it('says so when the edge does not answer, and can be asked once more', async () => {
      const { edge, client, options } = await lost();
      edge.down();
      const error = await settle(failure<GossipRepeatError>(client.calls.create(dial, options)));
      expect(error).toMatchObject({ code: 'unanswered', reason: 'connect_failed', outcome: 'unknown', bootIdBeforeDial: options.expectedBootId });
      edge.up();
      edge.fail({ method: 'POST', kind: 'answer', status: 401, code: 'unauthorized' });
      expect(await failure(client.calls.create(dial, options))).toMatchObject({ code: 'unanswered', reason: 'unauthorized' });
      edge.fail({ method: 'POST', kind: 'answer', status: 500, code: 'internal_error' });
      expect(await failure(client.calls.create(dial, options))).toMatchObject({ code: 'unanswered', bootIdBeforeDial: undefined });
      edge.fail({ kind: 'hang' });
      expect(await settle(failure(client.calls.create(dial, { ...options, recover: false })))).toMatchObject({ reason: 'timeout' });
      expect((await client.calls.create(dial, options)).replayed).toBe(true);
    });

    it('needs the key and a boot id', async () => {
      const { edge, client } = await ready();
      expect(await failure(client.calls.create(dial, { expectedBootId: edge.bootId }))).toMatchObject({ field: 'idempotencyKey' });
      expect(await failure(client.calls.create(dial, { idempotencyKey: 'k', expectedBootId: '' }))).toMatchObject({ field: 'expectedBootId' });
      expect(edge.log('POST')).toEqual([]);
    });
  });

  it('keeps the process up while it finds out about a lost dial', async () => {
    const { client, edge } = await ready();
    edge.fail({ method: 'POST', kind: 'lose_response' });
    edge.onRequest = (r) => void (r.method === 'POST' && edge.down());
    const timers = vi.spyOn(globalThis, 'setTimeout');
    const work = failure(client.calls.create(dial));
    await vi.advanceTimersByTimeAsync(100);
    const waiting = timers.mock.results.at(-1)?.value as NodeJS.Timeout;
    expect(timers.mock.calls.at(-1)?.[1]).toBe(500);
    expect(waiting.hasRef()).toBe(true);
    timers.mockRestore();
    await settle(work);
  });

  it('refuses a body that cannot be written as JSON, before anything is sent', async () => {
    const { edge, client } = await ready();
    const request = { ...dial, max_duration_s: 60n as unknown as number };
    expect(await failure(client.calls.create(request))).toMatchObject({ code: 'invalid_input', field: 'body', outcome: 'not_sent' });
    expect(edge.log('POST')).toEqual([]);
  });

  it('a token function that hangs is covered by the time-out and the signal', async () => {
    const { edge } = await ready();
    const client = clientFor(edge, { token: () => new Promise<string>(() => {}) });
    edge.requests.length = 0;
    expect(await settle(failure(client.calls.create(dial)))).toMatchObject({ code: 'timeout', outcome: 'not_sent', callbacksWillFollow: false });
    const controller = new AbortController();
    const aborted = failure(client.health({ signal: controller.signal }));
    controller.abort();
    expect(await aborted).toMatchObject({ code: 'aborted', outcome: 'not_sent' });
    expect(edge.requests).toEqual([]);
  });

  it('does not repeat when told not to, or when aborted', async () => {
    const { edge, client } = await ready();
    edge.fail({ method: 'POST', kind: 'lose_response' });
    await failure(client.calls.create(dial, { recover: false }));
    expect(edge.log('POST')).toHaveLength(1);
    const controller = new AbortController();
    edge.fail({ method: 'POST', kind: 'hang' });
    edge.onRequest = () => queueMicrotask(() => controller.abort());
    expect((await failure(client.calls.create(dial, { signal: controller.signal }))).code).toBe('aborted');
    expect(edge.log('POST')).toHaveLength(2);
  });

  it('tells observers about a trunk the edge does not have', async () => {
    const { client } = await ready();
    const unknown = vi.fn();
    client.observe({ onUnknownTrunk: unknown });
    const error = await failure<GossipApiError>(client.calls.create({ ...dial, trunk_id: 'other' }));
    expect(error).toMatchObject({ code: 'not_found', newKeyRequired: false, callbacksWillFollow: false });
    expect(unknown).toHaveBeenCalledWith('other');
  });

  it('resolves the hangup of a call that is over', async () => {
    const { edge, client } = await ready();
    const { call } = await client.calls.create(dial);
    expect(await client.calls.hangup(call.id)).toEqual({ ended: false });
    await edge.end(call.id);
    expect(await client.calls.hangup(call.id)).toEqual({ ended: true });
    edge.restart();
    expect(await client.calls.hangup(call.id)).toEqual({ ended: true });
    // A wrong address is not a call that ended.
    const lost = clientWith(answering(404, '{"error":{"code":"not_found","message":"m","details":{"resource":"route"}}}'));
    expect((await failure(lost.calls.hangup(call.id))).code).toBe('not_found');
  });
});

describe('over a real connection', () => {
  it('works, and sees refused, cut and slow connections for what they are', async () => {
    const edge = new FakeEdge();
    const baseUrl = await edge.listen();
    const client = new GossipClient({ baseUrl, token: edge.token, timeoutMs: 300 });
    try {
      await client.trunks.put('main', trunk());
      expect((await client.trunks.listAll()).map((t) => t.id)).toEqual(['main']);
      await client.trunks.delete('main');
      edge.fail({ kind: 'lose_response' });
      expect(await failure(client.health())).toMatchObject({ code: 'connection_lost', outcome: 'unknown' });
      edge.fail({ kind: 'hang' });
      expect(await failure(client.health())).toMatchObject({ code: 'timeout', outcome: 'unknown' });
    } finally {
      await edge.close();
    }
    expect(await failure(client.health())).toMatchObject({
      code: 'connect_failed',
      outcome: 'not_sent',
      systemCode: 'ECONNREFUSED',
    });
  });

  it('times out on a body that never ends', async () => {
    const server = createServer((_req, res) => {
      res.writeHead(200, { 'content-type': 'application/json' }).write('{');
    });
    await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', resolve));
    const { port } = server.address() as AddressInfo;
    try {
      const client = new GossipClient({ baseUrl: `http://127.0.0.1:${port}`, token: 'a', timeoutMs: 100 });
      expect(await failure(client.health())).toMatchObject({ code: 'timeout' });
    } finally {
      server.closeAllConnections();
      server.close();
    }
  });
});
