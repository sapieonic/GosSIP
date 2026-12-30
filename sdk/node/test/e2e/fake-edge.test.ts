/**
 * FakeEdge must answer like the real edge, or tests against it prove little. The same requests go
 * to both, and the answers must be equal apart from ids and times.
 */
import { afterAll, beforeAll, describe, expect, it } from 'vitest';
import { FakeEdge } from '../../src/testing/index.js';
import type { TrunkConfig } from '../../src/index.js';
import { canonicalJson } from '../../src/sync/desired.js';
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
  fake = new FakeEdge({
    consumer: 'agency',
    token: TOKEN,
    allowPrivateTrunkHosts: true,
    allowedUrlPrefixes: ['http://127.0.0.1:1/', 'ws://127.0.0.1:1/'],
  });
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

// --- Random requests -------------------------------------------------------------------------------

/** Values for each field, valid and not, on both sides of the limits. Nothing with 127.0.0.1: that is the real edge's own address. */
const TRUNK_VALUES: Record<string, unknown[]> = {
  host: [
    ...['', ' 10.20.30.40', 'http://x', 'a b', '10.20.30.40:5060', '::1', '[::1]', '[10.20.30.40]', '10.20.30.40.', 'a_b.example.com'],
    ...['does-not-exist.invalid', '2130706433', '127.1', '010.0.0.1', '256.1.1.1', '-a.example.com', 'a..b', 'x'.repeat(254)],
    ...['169.254.169.254', '224.0.0.1', '240.0.0.1', '0.0.0.0', '127.0.0.2', '192.168.0.1', '172.16.0.1', '100.64.0.1', 5, null],
  ],
  port: [0, 1, 65535, 65536, '5060', null, 5060.5, 5060.0],
  transport: ['udp', 'tcp', 'tls', 'UDP', '', null],
  auth: [
    ...[null, 'ip', [], {}, { mode: 'ip' }, { mode: 'none' }, { mode: 'ip', username: 'u' }, { mode: 'ip', extra: 1 }, { mode: 'ip', password: 'p' }],
    ...[{ mode: 'digest' }, { mode: 'digest', username: 'u' }, { mode: 'digest', password: 'p' }, { username: 'u', password: 'p' }],
    ...['', 'u"', 'a b', 'u+1', 'x'.repeat(128), 'x'.repeat(129)].map((username) => ({ mode: 'digest', username, password: 'p' })),
    ...['', '\n', 'é'.repeat(256), 'x'.repeat(257), 5].map((password) => ({ mode: 'digest', username: 'u', password })),
    ...['', 'r', 'x'.repeat(257), null].map((realm) => ({ mode: 'digest', username: 'u', password: 'p', realm })),
  ],
  register: [
    ...[null, {}, { enabled: false }, { enabled: true }, { enabled: 'yes' }, { enabled: false, extra: 1 }],
    ...[59, 60, 86_400, 86_401, 60.5].map((expires_s) => ({ enabled: false, expires_s })),
    ...['', 'a b', 'user', 'x'.repeat(65)].map((contact_user) => ({ enabled: false, contact_user })),
  ],
  number_format: ['e164_plus', 'e164_digits', 'national_0', 'national', 'e164', '', null],
  country_code: ['91', '1', '+91', '0', '1234', '', 91],
  caller_id_header: ['from', 'p_asserted_identity', 'p_preferred_identity', 'pai', ''],
  allowed_prefixes: [[], ['+91'], ['91'], ['+'], ['+91', '+91'], ['+91', 'x'], [`+${'1'.repeat(16)}`], Array(64).fill('+9'), Array(65).fill('+9'), null, '+91', [5]],
  allowed_caller_ids: [[], ['+918055500001'], ['abc'], Array(65).fill('+9'), null],
  inbound_source_cidrs: [
    ...[[], ['x'], ['10.0.0.1'], [5], null, Array(33).fill('10.0.0.0/24'), Array(32).fill('10.0.0.0/24')],
    ...['10.0.0.0/8', '10.0.0.0/16', '10.0.0.1/24', '10.0.0.1/32', '0.0.0.0/0', '10.0.0.0/33', '256.0.0.0/24', '10.00.0.0/24', '10.0.0.0/08'].map((c) => [c]),
    ...['169.254.0.0/16', '192.0.0.0/16', '198.18.1.0/24', '224.0.0.0/16', '127.0.0.2/32', '100.100.0.0/16'].map((c) => [c]),
    ['10.0.0.0/24', '169.254.1.0/24'],
  ],
  max_channels: [0, -1, 1, 10_000, 10_001, 1.5, '2', null],
  cps: [0, -1, 0.001, 1000, 1000.5, '1', null],
  codecs: [['pcma'], ['pcmu', 'pcma'], [], ['opus'], ['pcma', 'pcma'], ['pcma', 'pcmu', 'pcma'], null, 'pcma'],
  options: [{ enabled: false }, {}, { enabled: 'x' }, { enabled: false, extra: 1 }, null, ...[9, 10, 300, 301].map((interval_s) => ({ enabled: false, interval_s }))],
  extra: [1, null],
};
const urls = (scheme: string): unknown[] => [
  ...['', '/x', '//h', `${scheme}://127.0.0.1:1`, `${scheme}://127.0.0.1:1/`, `${scheme.toUpperCase()}://127.0.0.1:1/x`, `${scheme}s://127.0.0.1:1/x`],
  ...[`ftp://127.0.0.1:1/x`, `${scheme}://127.0.0.1:2/x`, `${scheme}://127.0.0.1/x`, `${scheme}://evil.example/x`, `${scheme}://u:p@127.0.0.1:1/x`],
  ...[`${scheme}:/127.0.0.1:1/x`, `${scheme}:127.0.0.1`, `${scheme}://`, `${scheme}://127.0.0.1:a/x`, `${scheme}://127.0.0.1:01/x`, `${scheme}://127.0.0.1.:1/x`, `${scheme}://[::1/x`],
  ...['x?t=1', 'x?t=a b', 'x#f', 'x?t=1#', 'a b', 'é', 'caf%C3%A9', '%zz', '%', 'a%2Fb', 'a%2eb', '../x', './x', 'a/..', 'a.', 'a./b', 'a;b', 'a\\b', 'a%5Cb'].map(
    (path) => `${scheme}://127.0.0.1:1/${path}`,
  ),
  ...['a|b', 'a"b', 'a%00', 'a%20', 'a%20b', 'a%EF%BC%8Fb', '..x/.y/x.json', "~!$&'()*+,=:@", 'a[b]', 'a<b', 'a\nb', 'a^b', 'a`b', 'a{b}', '...'].map((path) => `${scheme}://127.0.0.1:1/${path}`),
  ...[`${scheme}://127.0.0.1:1/${'x'.repeat(2048)}`, null, 5],
];
const DID_VALUES: Record<string, unknown[]> = {
  trunk_id: ['a', 'zz', '', null, 5, 'a/b', '.a', 'x'.repeat(65)],
  offer_url: urls('http'),
  fallback_clip_id: ['', 'none', 'None', '_a', 'x'.repeat(65), null],
  extra: [1],
};
const CALL_VALUES: Record<string, unknown[]> = {
  to: ['+918055500002', '918055500002', '+0123456789', '', null, 5, '+123456', '+1234567890123456', '+441632960000', '+910441632960'],
  from: ['+918055500001', 'abc', '+441632960000', '+910441632960', null],
  trunk_id: ['zz', 'a/b', '', null, 'national', 'national_0', 'digits', 'limited'],
  stream_url: urls('ws'),
  stream_params: [{ a: 'b' }, { a: 1 }, {}, { 'a b': 'c' }, { '': 'c' }, { a: 'x'.repeat(1025) }, null, [], Object.fromEntries(Array.from({ length: 33 }, (_, i) => [`k${i}`, 'v']))],
  callback_urls: [{}, null, { other: 'http://127.0.0.1:1/x' }, ...urls('http').map((hangup) => ({ hangup })), { 'inbound-status': 'http://127.0.0.1:2/' }],
  ring_timeout_s: [4, 5, 180, 181, 30.5, null],
  max_duration_s: [9, 10, 14_400, 14_401, '60'],
  record: [false, 'x', null],
  client_ref: ['x', '', null, 5, 'é'.repeat(128), 'x'.repeat(129)],
  extra: [1],
};

/** Mulberry32: the same requests on every run. */
function random(seed: number): () => number {
  return () => {
    seed = (seed + 0x6d2b79f5) | 0;
    let t = Math.imul(seed ^ (seed >>> 15), 1 | seed);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 2 ** 32;
  };
}

type Verdict = { status: number; code?: string; field?: string; problem?: string; body?: unknown };
/** What a consumer sees, without ids, times and the texts for people. */
async function verdict(base: string, step: Step): Promise<Verdict> {
  const { status, body } = (await answer(base, step)) as { status: number; body: { error?: { code: string; details: Record<string, string> } } | null };
  if (!body?.error) return { status, body: JSON.parse(canonicalJson(body ?? null)) as unknown };
  const { field, problem } = body.error.details ?? {};
  return { status, code: body.error.code, ...(field === undefined ? {} : { field }), ...(problem === undefined ? {} : { problem }) };
}

describe('FakeEdge refuses what the real edge refuses', () => {
  const minimalCall = { to: '+918055500002', from: DID, trunk_id: 'zz', stream_url: STREAM };
  const kinds = [
    { name: 'trunk', method: 'PUT', values: TRUNK_VALUES, base: minimal, paths: ['/v1/trunks/t'] },
    { name: 'number', method: 'PUT', values: DID_VALUES, base: { trunk_id: 'a' }, paths: [`/v1/dids/${encodeURIComponent(DID)}`] },
    { name: 'call', method: 'POST', values: CALL_VALUES, base: minimalCall, paths: ['/v1/calls'] },
  ];

  beforeAll(async () => {
    for (const base of [fakeUrl, real.control]) {
      const trunks: [string, Partial<TrunkConfig>][] = [
        ['a', {}],
        ['digits', { number_format: 'e164_digits' }],
        ['national', { number_format: 'national' }],
        ['national_0', { number_format: 'national_0' }],
        ['limited', { allowed_prefixes: ['+44'], allowed_caller_ids: ['+91'] }],
      ];
      for (const [id, config] of trunks) {
        await answer(base, ['PUT', `/v1/trunks/${id}`, { ...minimal, max_channels: 100, cps: 100, ...config }]);
      }
    }
  });
  /** Whether both answers would place a call; those are for sdk.test.ts, with a carrier behind. */
  const dials = (step: Step) => step[0] === 'POST' && /^(national|national_0|digits|limited)$/.test(String((step[2] as Record<string, unknown>)['trunk_id']));

  async function compare(step: Step, exact: boolean): Promise<string | undefined> {
    const mine = await verdict(fakeUrl, step);
    if (mine.status === 201 && dials(step)) return undefined; // the real edge has nobody to call here
    const theirs = await verdict(real.control, step);
    if (!exact) for (const v of [mine, theirs]) delete v.field, delete v.problem;
    const [a, b] = [JSON.stringify(mine), JSON.stringify(theirs)];
    return a === b ? undefined : `${step[0]} ${step[1]} ${JSON.stringify(step[2])?.slice(0, 300)}\n  fake ${a}\n  real ${b}`;
  }

  it.each(kinds)('each value of each field of a $name, and each field missing', async ({ method, values, base, paths }) => {
    const differences: (string | undefined)[] = [];
    for (const path of paths) {
      for (const field of Object.keys(base)) differences.push(await compare([method, path, { ...base, [field]: undefined }], true));
      for (const [field, all] of Object.entries(values)) {
        for (const value of all) differences.push(await compare([method, path, { ...base, [field]: value }], true));
      }
      for (const body of [null, [], 'x', 5]) differences.push(await compare([method, path, body], true));
    }
    expect(differences.filter(Boolean)).toEqual([]);
  });

  it('identifiers in the path', async () => {
    const differences: (string | undefined)[] = [];
    for (const method of ['GET', 'PUT', 'DELETE'] as const) {
      for (const id of ['.a', '%20', 'x%2Fy', 'x'.repeat(65), 'a.b', '%C3%A9']) differences.push(await compare([method, `/v1/trunks/${id}`, method === 'PUT' ? minimal : undefined], true));
      for (const id of ['%2B91805', '918055500001', '%2B0123456789', '%2B1234567890123456', '+918055500009', '%2B918055500009']) {
        differences.push(await compare([method, `/v1/dids/${id}`, method === 'PUT' ? { trunk_id: 'a' } : undefined], true));
      }
      if (method !== 'PUT') for (const id of ['x', 'call_1']) differences.push(await compare([method, `/v1/calls/${id}`], true));
    }
    expect(differences.filter(Boolean)).toEqual([]);
  });

  it('numbers that a trunk cannot dial, and only those', async () => {
    const numbers = ['+918055500002', '+441632960000', '+910441632960', '+9100441632960', '+91', '+12025550123'];
    const steps = ['digits', 'national', 'national_0', 'limited'].flatMap((trunk_id) =>
      numbers.flatMap((n) => [{ to: n }, { from: n }].map((numbers): Step => ['POST', '/v1/calls', { ...minimalCall, ...numbers, trunk_id }])),
    );
    const differences: (string | undefined)[] = [];
    // The edge allows this consumer five calls at once.
    await Promise.all(
      Array.from({ length: 4 }, async () => {
        for (let step = steps.pop(); step; step = steps.pop()) {
          if ((await verdict(fakeUrl, step)).status !== 201) differences.push(await compare(step, true));
          // Nobody answers there, so an INVITE that went out ends like this.
          else if ((await verdict(real.control, step)).code !== 'not_sent') differences.push(`only the real edge refuses ${JSON.stringify(step[2])}`);
        }
      }),
    );
    expect(differences.filter(Boolean)).toEqual([]);
  });

  it('several wrong and right values together', async () => {
    const seed = Number(process.env['SEED'] ?? 1);
    const next = random(seed);
    const pick = <T>(all: T[]): T => all[Math.floor(next() * all.length)]!;
    const differences: (string | undefined)[] = [];
    for (let i = 0; i < 1_500; i++) {
      const { method, values, base, paths } = pick(kinds);
      const body: Record<string, unknown> = { ...base };
      for (let n = 1 + Math.floor(next() * 3); n > 0; n--) {
        const field = pick(Object.keys(values));
        if (next() < 0.1) delete body[field];
        else body[field] = pick(values[field]!);
      }
      // Which of several mistakes the edge names depends on nothing a consumer may rely on.
      differences.push(await compare([method, pick(paths), body], false));
    }
    expect(differences.filter(Boolean), `seed ${seed}`).toEqual([]);
  }, 60_000);
});
