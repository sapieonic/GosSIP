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
  GossipError,
  GossipInputError,
  GossipResponseError,
  isGossipError,
} from '../src/index.js';
import { FakeEdge, newId } from '../src/testing/index.js';
import { BASE_URL, clientFor, fixture, number, readApi, recordingLogger, trunk } from './support.js';

const dial: CallCreateRequest = {
  to: number(1),
  from: number(2),
  trunk_id: 'main',
  stream_url: 'wss://voice.example.com/media?token=stream-secret',
};

/** The error a promise rejects with. */
async function failure<E extends GossipError = GossipError>(work: Promise<unknown>): Promise<E> {
  try {
    await work;
  } catch (error) {
    expect(error).toBeInstanceOf(GossipError);
    return error as E;
  }
  throw new Error('did not reject');
}

const answering = (status: number, body: string, headers: Record<string, string> = {}): typeof fetch =>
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
