import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { DidConfig, TrunkConfig } from '../../src/index.js';
import { FakeEdge } from '../../src/testing/index.js';
import { number, trunk } from '../support.js';
import { CHECK, Database, MINUTE, pass, random, Replica, settle, setUp } from './support.js';

beforeEach(() => void vi.useFakeTimers());
afterEach(() => void vi.restoreAllMocks());

const HOUR = 60 * MINUTE;
const failOnce = { kind: 'answer', status: 500, code: 'internal_error' } as const;

/** How many requests come in the minute after everything had time to settle, without a safety check. */
async function restless(edge: FakeEdge): Promise<number> {
  await pass(5_000);
  const before = edge.requests.length;
  await pass(MINUTE);
  return edge.requests.length - before;
}

describe('an item that failed and is then no longer tried does not keep the sync running', () => {
  it('a number whose trunk left the source', async () => {
    const { edge, db, sync } = setUp();
    db.trunks.set('a', trunk()).set('b', trunk());
    db.dids.set(number(1), { trunk_id: 'a' });
    edge.fail({ method: 'PUT', path: /dids/, ...failOnce });
    sync.start();
    await settle();
    db.trunks.delete('a');
    void sync.requestSync();
    expect(await restless(edge)).toBe(0);
    expect(sync.status().problems).toMatchObject([{ id: number(1), code: 'trunk_not_in_source' }]);
  });

  it('a number whose trunk vanished and cannot come back', async () => {
    const { edge, db, sync } = setUp();
    db.trunks.set('a', trunk({ host: 'one.example.com' }));
    db.dids.set(number(1), { trunk_id: 'a' });
    edge.onRequest = (r) => {
      if (r.method !== 'PUT' || !r.path.includes('dids')) return;
      edge.onRequest = undefined;
      edge.removeTrunk('a');
      edge.dns.set('one.example.com', []);
    };
    sync.start();
    expect(await restless(edge)).toBe(0);
    expect(sync.status().problems.map((p) => p.code).sort()).toEqual(['invalid_trunk_host', 'trunk_not_on_edge']);
  });

  it('a trunk that a number outside the source still uses', async () => {
    const db = new Database();
    const { edge, sync } = setUp({ source: async () => ({ trunks: db.read().trunks }) });
    db.trunks.set('a', trunk()).set('b', trunk());
    sync.start();
    await settle();
    db.trunks.delete('a');
    edge.onRequest = (r) => {
      if (r.method !== 'DELETE') return;
      edge.onRequest = undefined;
      edge.setDid(number(1), { trunk_id: 'a' });
    };
    void sync.requestSync();
    expect(await restless(edge)).toBe(0);
    expect(sync.status().problems).toMatchObject([{ id: 'a', status: 'blocked' }]);
    // It goes as soon as a check finds the way free.
    edge.removeDid(number(1));
    await pass(CHECK);
    expect(edge.trunkIds).toEqual(['b']);
  });

  it('a trunk whose deletion failed before the source became empty', async () => {
    const { edge, db, sync } = setUp();
    db.trunks.set('a', trunk()).set('b', trunk());
    sync.start();
    await settle();
    db.trunks.delete('a');
    edge.fail({ method: 'DELETE', ...failOnce });
    void sync.requestSync();
    await settle();
    db.trunks.delete('b');
    void sync.requestSync();
    expect(await restless(edge)).toBe(0);
    expect(sync.status().emptySource).toBe(true);
  });
});

it('the timer leaves a second between its runs, whatever the back-off is set to', async () => {
  const { edge, sync } = setUp({ retryBaseMs: 1, retryMaxMs: 1 });
  edge.fail({ times: Number.POSITIVE_INFINITY, ...failOnce });
  sync.start();
  await pass(MINUTE);
  const runs = edge.log().filter((r) => r === 'GET /v1/health').length;
  expect(runs).toBeGreaterThan(50);
  expect(runs).toBeLessThanOrEqual(62);
});

describe('the clock of the machine is set', () => {
  const HOURS = [-5, 5];

  it.each(HOURS)('by %i hours: the safety check comes when it would have', async (hours) => {
    const { edge, db, sync } = setUp();
    db.trunks.set('a', trunk());
    sync.start();
    await settle();
    vi.setSystemTime(Date.now() + hours * HOUR);
    edge.removeTrunk('a');
    const before = edge.requests.length;
    await pass(CHECK * 0.7);
    expect(edge.requests.length).toBe(before);
    expect(sync.status().nextRunAt!.getTime() - Date.now()).toBeGreaterThan(0);
    expect(sync.status().nextRunAt!.getTime() - Date.now()).toBeLessThanOrEqual(CHECK);
    await pass(CHECK * 0.3);
    expect(edge.trunkIds).toEqual(['a']);
  });

  it.each(HOURS)('by %i hours: a failed run and a failed item are tried again soon', async (hours) => {
    const { edge, db, sync } = setUp();
    db.trunks.set('a', trunk());
    edge.fail({ kind: 'refuse' });
    sync.start();
    await settle();
    vi.setSystemTime(Date.now() + hours * HOUR);
    edge.fail({ method: 'PUT', ...failOnce });
    await pass(1_000);
    expect(sync.status().problems).toMatchObject([{ id: 'a', status: 'failed' }]);
    vi.setSystemTime(Date.now() + hours * HOUR);
    await pass(2_100);
    expect(edge.trunkIds).toEqual(['a']);
  });
});

describe('random failures and edits', () => {
  it.each(Array.from({ length: 40 }, (_, i) => i + 1))('seed %i: few runs, and the right end', async (seed) => {
    const next = random(seed);
    const pick = <T>(items: readonly T[]): T => items[Math.floor(next() * items.length)]!;
    vi.spyOn(Math, 'random').mockImplementation(next);
    const managesNumbers = next() < 0.75;
    const db = new Database();
    const edge = new FakeEdge({ deliver: () => 204 });
    const { sync } = new Replica(edge, db, managesNumbers ? {} : { source: async () => ({ trunks: db.read().trunks }) });
    edge.dns.set('gone.example.com', []);
    edge.setForeignNumber(number(4));
    const ids = ['a', 'b', 'c', 'd'];
    const anyNumber = () => number(Math.floor(next() * 5));
    const editTrunk = () =>
      db.trunks.set(pick(ids), trunk({ cps: 1 + Math.floor(next() * 3), host: pick(['one.example.com', 'two.example.com', 'gone.example.com']) }));

    let runs = 0;
    edge.onRequest = (r) => void (r.path === '/v1/health' && runs++);
    // Each of these may cost a run or a few; between them time only passes.
    let events = 0;
    const steps: (() => unknown)[] = [
      () => editTrunk(),
      () => editTrunk(),
      () => db.trunks.delete(pick(ids)),
      () => db.dids.set(anyNumber(), { trunk_id: pick(ids) }),
      () => db.dids.delete(anyNumber()),
      () => edge.fail({ method: pick(['PUT', 'DELETE']), ...failOnce }),
      () => edge.fail({ method: pick(['PUT', 'DELETE']), kind: 'lose_response' }),
      () => edge.fail({ method: 'PUT', path: /dids/, kind: 'answer', status: 409, code: 'conflict', details: { did_count: 1 } }),
      () => edge.fail({ kind: 'answer', status: 429, code: 'rate_limited', retryAfterS: 2 }),
      () => edge.trunkIds.length > 0 && !managesNumbers && edge.setDid(number(Math.floor(next() * 4)), { trunk_id: pick(edge.trunkIds) }),
    ];
    editTrunk();
    sync.start();
    for (let hour = 0; hour < 2; hour++) {
      runs = events = 0;
      while (events < 60) {
        events++;
        pick(steps)();
        void sync.requestSync();
        await pass(Math.floor(next() * 2 * MINUTE));
      }
      // One for each request, a few tries for each failure, and the checks.
      expect(runs).toBeLessThan(60 * 5 + 40);
    }

    edge.clearFaults();
    if (db.trunks.size === 0) db.trunks.set('a', trunk());
    if (db.dids.size === 0) db.dids.set(number(0), { trunk_id: 'a' });
    void sync.requestSync();
    await pass(2 * CHECK);
    runs = 0;
    await pass(HOUR);
    // A check comes after 3:45 to 5 minutes, and nothing else is left to do.
    expect(runs).toBeLessThanOrEqual(16);

    const resolves = (c: TrunkConfig | undefined) => c !== undefined && c.host !== 'gone.example.com';
    for (const [id, config] of db.trunks) if (resolves(config)) expect(edge.trunkConfig(id)).toEqual(config);
    const usable = ([n, c]: [string, DidConfig]) => n !== number(4) && resolves(db.trunks.get(c.trunk_id));
    if (managesNumbers) {
      for (const [n, config] of [...db.dids].filter(usable)) expect(edge.numbers[n]).toBe(config.trunk_id);
      for (const n of Object.keys(edge.numbers)) expect(db.dids.has(n)).toBe(true);
      // A number whose new trunk cannot be made stays on the old one, and so does that trunk.
      const waiting = [...db.dids].filter(([, c]) => !resolves(db.trunks.get(c.trunk_id))).map(([n]) => edge.numbers[n]);
      expect(edge.trunkIds.filter((id) => !db.trunks.has(id) && !waiting.includes(id))).toEqual([]);
    } else {
      const used = new Set(Object.values(edge.numbers));
      expect(edge.trunkIds.filter((id) => !db.trunks.has(id) && !used.has(id))).toEqual([]);
    }
  });
});
