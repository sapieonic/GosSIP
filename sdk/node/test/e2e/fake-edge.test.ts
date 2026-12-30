/**
 * FakeEdge must answer like the real edge, or tests against it prove little. The same requests go
 * to both, and the answers must be equal apart from ids and times.
 */
import { afterAll, beforeAll, describe, expect, it } from 'vitest';
import { FakeEdge } from '../../src/testing/index.js';
import type { TrunkConfig } from '../../src/index.js';
import { RealEdge, TOKEN } from './harness.js';

// The real edge refuses documentation addresses, so this is a private one. Nothing is sent to it.
const ADDRESS = '10.20.30.40';
const DID = '+918055500001';
const STREAM = 'ws://127.0.0.1:1/media';

const minimal: TrunkConfig = {
  host: ADDRESS,
  transport: 'udp',
  auth: { mode: 'ip' },
  number_format: 'e164_plus',
  caller_id_header: 'from',
  max_channels: 2,
  cps: 1,
  options: { enabled: false },
};
const full: TrunkConfig = {
  ...minimal,
  port: 5080,
  transport: 'tcp',
  auth: { mode: 'digest', username: 'u', password: 'p', realm: 'r' },
  country_code: '44',
  allowed_prefixes: ['+91'],
  allowed_caller_ids: [DID],
  inbound_source_cidrs: ['10.20.30.0/24'],
  codecs: ['pcmu'],
  options: { enabled: false, interval_s: 60 },
};

let real: RealEdge;
let fake: FakeEdge;
let fakeUrl = '';
beforeAll(async () => {
  real = await RealEdge.prepare('127.0.0.1:1', '15200-15299');
  await real.start();
  fake = new FakeEdge({ consumer: 'agency', token: TOKEN, allowPrivateTrunkHosts: true });
  fake.dns.set('does-not-exist.invalid', []);
  fakeUrl = await fake.listen();
});
afterAll(async () => {
  await fake?.close();
  await real?.dispose();
});

type Step = [method: string, path: string, body?: unknown, headers?: Record<string, string>];
const steps: Step[] = [
  ['GET', '/v1/trunks'],
  ['GET', '/v1/trunks/none'],
  ['PUT', '/v1/trunks/a', minimal],
  ['PUT', '/v1/trunks/a', minimal],
  ['PUT', '/v1/trunks/b', full],
  ['PUT', '/v1/trunks/b', { ...full, auth: { ...full.auth, password: 'other' } }],
  ['GET', '/v1/trunks/b'],
  ['PUT', '/v1/trunks/x', { ...minimal, max_channels: 0 }],
  ['PUT', '/v1/trunks/x', { ...minimal, host: undefined }],
  ['PUT', '/v1/trunks/x', { ...minimal, host: 'does-not-exist.invalid' }],
  ['GET', '/v1/trunks?limit=1'],
  ['GET', '/v1/trunks?limit=1&cursor=dDE6YQ'],
  ['GET', '/v1/trunks?cursor=a'],
  ['PUT', '/v1/trunks/x', { ...full, auth: { mode: 'digest', username: 'u' } }],
  ['PUT', '/v1/trunks/x', { ...full, auth: { mode: 'digest', password: 'p' } }],
  ['PUT', '/v1/trunks/x'],
  ['PUT', `/v1/dids/${encodeURIComponent(DID)}`, {}],
  ['POST', '/v1/calls', { to: DID, from: DID, trunk_id: 'a' }],
  ['GET', '/v1/trunks?limit=501'],
  ['GET', '/v1/trunks?limit=0'],
  ['PUT', `/v1/dids/${encodeURIComponent(DID)}`, { trunk_id: 'none' }],
  ['PUT', `/v1/dids/${encodeURIComponent(DID)}`, { trunk_id: 'a' }],
  ['PUT', `/v1/dids/${encodeURIComponent(DID)}`, { trunk_id: 'b' }],
  ['GET', '/v1/dids?trunk_id=a'],
  ['GET', '/v1/dids'],
  ['PUT', '/v1/dids/12', { trunk_id: 'a' }],
  ['DELETE', '/v1/trunks/b'],
  ['DELETE', `/v1/dids/${encodeURIComponent(DID)}`],
  ['DELETE', `/v1/dids/${encodeURIComponent(DID)}`],
  ['DELETE', '/v1/trunks/b'],
  ['DELETE', '/v1/trunks/b'],
  ['GET', '/v1/calls/call_01ARZ3NDEKTSV4RRFFQ69G5FAV'],
  ['DELETE', '/v1/calls/call_01ARZ3NDEKTSV4RRFFQ69G5FAV'],
  ['POST', '/v1/calls', { to: DID, from: DID, trunk_id: 'none', stream_url: STREAM }],
  ['GET', '/v1/nothing'],
  ['GET', '/v1/trunks', undefined, { authorization: 'Bearer wrong' }],
];

async function answer(base: string, [method, path, body, headers]: Step): Promise<unknown> {
  const response = await fetch(base + path, {
    method,
    headers: { authorization: `Bearer ${TOKEN}`, 'content-type': 'application/json', ...headers },
    ...(body === undefined ? {} : { body: JSON.stringify(body) }),
  });
  const text = await response.text();
  const value = text === '' ? undefined : (JSON.parse(text) as { error?: { message?: string } });
  if (value?.error) delete value.error.message;
  return {
    status: response.status,
    bootId: response.headers.get('x-gossip-boot-id')?.slice(0, 5),
    requestId: response.headers.has('x-request-id'),
    body: JSON.parse(JSON.stringify(value ?? null).replace(/"\d{4}-\d\d-\d\dT[^"]+Z"/g, '"<time>"')) as unknown,
  };
}

describe('FakeEdge answers like the real edge', () => {
  it.each(steps.map((s, i) => [`${i} ${s[0]} ${s[1]}`, s] as const))('%s', async (_name, step) => {
    expect(await answer(fakeUrl, step)).toEqual(await answer(real.control, step));
  });

  it('and has the same fields in health', async () => {
    const [mine, theirs] = (await Promise.all([
      answer(fakeUrl, ['GET', '/v1/health']),
      answer(real.control, ['GET', '/v1/health']),
    ])) as { body: Record<string, unknown> }[];
    expect(Object.keys(mine!.body).sort()).toEqual(Object.keys(theirs!.body).sort());
    expect(mine!.body['trunks']).toEqual(theirs!.body['trunks']);
  });

  it('and keeps what an identical PUT must keep', async () => {
    for (const base of [fakeUrl, real.control]) {
      const put = async (body: unknown) =>
        (await (await fetch(`${base}/v1/trunks/keep`, {
          method: 'PUT',
          headers: { authorization: `Bearer ${TOKEN}`, 'content-type': 'application/json' },
          body: JSON.stringify(body),
        })).json()) as { updated_at: string };
      const first = await put(full);
      expect(await put(full)).toEqual(first);
      const changed = await put({ ...full, auth: { ...full.auth, password: 'rotated' } });
      expect(changed.updated_at).not.toBe(first.updated_at);
    }
  });
});
