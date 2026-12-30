import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { DidConfig, SyncLock, TrunkConfig } from '../../src/index.js';
import { FakeEdge } from '../../src/testing/index.js';
import { number, trunk } from '../support.js';
import { CHECK, Database, gate, MINUTE, pass, random, Replica, reported, settle, setUp } from './support.js';

beforeEach(() => void vi.useFakeTimers());

async function two(options: ConstructorParameters<typeof Replica>[2] = {}) {
  const edge = new FakeEdge();
  const db = new Database();
  db.trunks.set('main', trunk());
  const a = new Replica(edge, db, options);
  const b = new Replica(edge, db, options);
  a.sync.start();
  b.sync.start();
  await settle();
  edge.requests.length = 0;
  return { edge, db, a, b };
}

describe('two replicas without a lock', () => {
  it('a late writer finds and repairs its own stale write', async () => {
    const { edge, db, a, b } = await two();
    const held = gate();
    // A read the first edit and is about to write it ...
    db.trunks.set('main', trunk({ cps: 1 }));
    edge.onRequest = async (r) => {
      if (r.method === 'PUT' && (r.body as TrunkConfig).cps === 1) await held.wait;
    };
    const late = a.sync.requestSync();
    await settle();
    // ... when a second edit comes in through B, which pushes it first.
    db.trunks.set('main', trunk({ cps: 2 }));
    await reported(b.sync.requestSync());
    expect(edge.trunk('main')?.cps).toBe(2);
    held.open();
    await reported(late);
    expect(edge.trunk('main')?.cps).toBe(2);
  });

  it('the same with a password, which cannot be read back', async () => {
    const { edge, db, a, b } = await two();
    const password = (p: string) => trunk({ auth: { mode: 'digest', username: 'acct-1', password: p } });
    const held = gate();
    db.trunks.set('main', password('pw-two'));
    edge.onRequest = async (r) => {
      if (r.method === 'PUT' && (r.body as TrunkConfig).auth.password === 'pw-two') await held.wait;
    };
    const late = a.sync.requestSync();
    await settle();
    db.trunks.set('main', password('pw-three'));
    await reported(b.sync.requestSync());
    held.open();
    await reported(late);
    expect(edge.trunkConfig('main')?.auth.password).toBe('pw-three');
    // Checks of either replica keep it so, and settle down.
    await pass(4 * CHECK);
    edge.requests.length = 0;
    await pass(4 * CHECK);
    expect(edge.trunkConfig('main')?.auth.password).toBe('pw-three');
    expect(edge.log('PUT')).toEqual([]);
  });

  it('a stale reader does not delete what another replica has just added', async () => {
    const { edge, db, a, b } = await two();
    // A lists the edge, then is slow to read its database.
    const held = gate();
    edge.onRequest = async (r) => {
      if (r.path === '/v1/dids') {
        edge.onRequest = undefined;
        await held.wait;
      }
    };
    const slow = a.sync.requestSync();
    await settle();
    db.trunks.set('new', trunk({ host: 'new.example.com' }));
    db.dids.set(number(1), { trunk_id: 'new' });
    await reported(b.sync.requestSync());
    held.open();
    await reported(slow);
    expect(edge.log('DELETE')).toEqual([]);
    expect(edge.trunkIds).toEqual(['main', 'new']);
  });

  it('do not fight over a name server that rotates its answers', async () => {
    const { edge, db, a, b } = await two();
    let n = 0;
    edge.onRequest = (r) => {
      if (r.method === 'PUT') edge.dns.set('sip.carrier.example.com', n++ % 2 ? ['203.0.113.10'] : ['203.0.113.11']);
    };
    db.trunks.set('main', trunk({ cps: 1 }));
    void a.sync.requestSync();
    void b.sync.requestSync();
    await pass(40 * CHECK);
    // Over more than three hours: the edit, and at most a few to find out that it is the name server.
    expect(edge.replacements).toBeLessThanOrEqual(6);
    const before = edge.replacements;
    await pass(40 * CHECK);
    expect(edge.replacements).toBe(before);
  });
});

describe('the lock', () => {
  function sharedLock() {
    let held = false;
    let releases = 0;
    const lock: SyncLock = {
      acquire: async () => {
        if (held) return null;
        held = true;
        return () => {
          held = false;
          releases++;
        };
      },
    };
    return { lock, take: () => (held = true), free: () => (held = false), isHeld: () => held, releases: () => releases };
  }

  it('that another replica holds delays the run, and the caller is told only when it is done', async () => {
    const { lock, take, free, isHeld } = sharedLock();
    const { edge, db, a } = await two({ lock });
    // One of them had to wait for its first run.
    await pass(3_000);
    edge.requests.length = 0;
    take();
    db.trunks.set('main', trunk({ cps: 1 }));
    let done = false;
    void a.sync.requestSync().then(() => (done = true));
    await pass(10_000);
    expect(done).toBe(false);
    expect(edge.log('PUT')).toEqual([]);
    free();
    await pass(2_000);
    expect(done).toBe(true);
    expect(edge.trunk('main')?.cps).toBe(1);
    expect(isHeld()).toBe(false);
  });

  it('is given back when the run fails', async () => {
    const { lock, isHeld, releases } = sharedLock();
    const { sync } = setUp({ lock, source: () => Promise.reject(new Error('db')) });
    sync.start();
    await settle();
    expect(releases()).toBe(1);
    expect(isHeld()).toBe(false);
  });

  it.each([
    ['fails', () => Promise.reject(new Error('redis down'))],
    ['never answers', () => new Promise<never>(() => {})],
  ])('that %s does not keep trunks off the edge', async (_name, acquire) => {
    const { edge, db, replica, sync } = setUp({ lock: { acquire } });
    db.trunks.set('main', trunk());
    sync.start();
    await pass(10_000);
    expect(edge.trunkIds).toEqual(['main']);
    expect(replica.errors).toMatchObject([{ phase: 'lock' }]);
  });

  it('that is granted too late is given back', async () => {
    const held = gate();
    const release = vi.fn();
    const { sync } = setUp({ lock: { acquire: () => held.wait.then(() => release) } });
    sync.start();
    await pass(11_000);
    held.open();
    await settle();
    expect(release).toHaveBeenCalledTimes(1);
  });

  it('that is never given back does not stop the sync', async () => {
    const acquire = vi.fn(async () => () => new Promise<void>(() => {}));
    const { edge, db, replica, sync } = setUp({ lock: { acquire } });
    sync.start();
    await settle();
    db.trunks.set('main', trunk());
    const report = sync.requestSync();
    await pass(5_000);
    expect(edge.trunkIds).toEqual(['main']);
    expect(await reported(report, 5_000)).toMatchObject({ outcome: 'complete' });
    expect(replica.errors.map((e) => e.phase)).toEqual(['lock', 'lock']);
    expect(sync.status()).toMatchObject({ state: 'synced', running: false });
  });

  it('that is never free is waited for a minute, then left aside, and used again when it works', async () => {
    let free = false;
    const release = vi.fn();
    const { edge, db, replica, sync } = setUp({ lock: { acquire: async () => (free ? release : null) } });
    db.trunks.set('main', trunk());
    sync.start();
    const report = sync.requestSync();
    await pass(55_000);
    expect(edge.trunkIds).toEqual([]);
    expect(await reported(report, 10_000)).toMatchObject({ outcome: 'complete' });
    expect(edge.trunkIds).toEqual(['main']);
    // It is said once, and the next run does not wait another minute.
    db.trunks.set('main', trunk({ cps: 1 }));
    await reported(sync.requestSync());
    expect(edge.trunk('main')?.cps).toBe(1);
    expect(replica.errors.map((e) => e.phase)).toEqual(['lock']);
    expect(replica.logger.lines.filter((l) => /has been taken for 60 s/.test(l.message))).toHaveLength(1);
    free = true;
    await reported(sync.requestSync());
    expect(release).toHaveBeenCalledTimes(1);
  });

  it('is not taken just to look at the boot id', async () => {
    const acquire = vi.fn(async () => () => {});
    const { edge, db, sync } = setUp({ lock: { acquire } });
    db.trunks.set('main', trunk());
    sync.start();
    await settle();
    sync.handleCallback(edge.edgeStarted('boot_01ARZ3NDEKTSV4RRFFQ69G5FAV'));
    await settle();
    expect(acquire).toHaveBeenCalledTimes(1);
  });
});

describe('whatever happens, the edge ends up equal to the database', () => {
  it.each(Array.from({ length: 40 }, (_, i) => i + 1))('seed %i', async (seed) => {
    const next = random(seed);
    const pick = <T>(items: readonly T[]): T => items[Math.floor(next() * items.length)]!;
    vi.spyOn(Math, 'random').mockImplementation(next);
    const edge = new FakeEdge();
    const db = new Database();
    const replicas = [new Replica(edge, db), new Replica(edge, db)];
    edge.onRequest = () => new Promise((resolve) => setTimeout(resolve, Math.floor(next() * 40)));
    const ids = ['a', 'b', 'c', 'd'];
    const editTrunk = () =>
      db.trunks.set(
        pick(ids),
        trunk({ host: `${pick(ids)}.example.com`, cps: 1 + Math.floor(next() * 3), auth: { mode: 'digest', username: 'u', password: pick(['p1', 'p2', 'p3']) } }),
      );
    const announce = () => pick(replicas).sync.requestSync();
    const steps: (() => unknown)[] = [
      () => (editTrunk(), announce()),
      () => (editTrunk(), announce()),
      () => editTrunk(),
      () => (db.dids.set(number(Math.floor(next() * 5)), { trunk_id: pick(ids) }), announce()),
      // Never the last one: a source without numbers is not believed (items.test.ts).
      () => (db.dids.size > 1 && db.dids.delete(pick([...db.dids.keys()])), announce()),
      () => (db.trunks.size > 1 && db.trunks.delete(pick([...db.trunks.keys()])), announce()),
      () => {
        edge.restart();
        if (next() < 0.5) pick(replicas).sync.handleCallback(edge.edgeStarted());
      },
      () => edge.fail({ kind: pick(['refuse', 'hang', 'lose_response'] as const), times: 1 + Math.floor(next() * 4) }),
      () => edge.fail({ kind: 'answer', status: 500, code: 'internal_error' }),
      () => edge.fail({ kind: 'answer', status: 429, code: 'rate_limited', retryAfterS: 3 }),
      () => {
        const { sync } = pick(replicas);
        void sync.stop();
        sync.start();
      },
      () => pick(replicas).client.trunks.get('a').catch(() => {}),
    ];
    editTrunk();
    for (const r of replicas) r.sync.start();
    for (let i = 0; i < 60; i++) {
      void pick(steps)();
      await pass(Math.floor(next() * 400));
    }
    edge.clearFaults();
    // Two checks of each replica: one to find the last unannounced change, one to spare.
    await pass(3 * CHECK + MINUTE);

    const wantedDids = Object.fromEntries(
      [...db.dids].filter(([, d]: [string, DidConfig]) => db.trunks.has(d.trunk_id)).map(([n, d]) => [n, d.trunk_id]).sort(),
    );
    expect(edge.trunkIds).toEqual([...db.trunks.keys()].sort());
    for (const [id, config] of db.trunks) expect(edge.trunkConfig(id)).toEqual(config);
    expect(edge.numbers).toEqual(wantedDids);
    // And there it stays, without another push.
    edge.requests.length = 0;
    await pass(4 * CHECK);
    expect(edge.requests.every((r) => r.method === 'GET')).toBe(true);
    vi.restoreAllMocks();
  });
});
