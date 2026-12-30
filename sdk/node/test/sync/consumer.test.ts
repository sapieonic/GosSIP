import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { GossipInputError, TrunkSync } from '../../src/index.js';
import { FakeEdge } from '../../src/testing/index.js';
import { clientFor, number, trunk } from '../support.js';
import { CHECK, Database, MINUTE, pass, random, Replica, reported, settle, setUp } from './support.js';

beforeEach(() => void vi.useFakeTimers());
afterEach(() => void vi.restoreAllMocks());

const writes = (edge: FakeEdge) => edge.log().filter((line) => !line.startsWith('GET'));

describe('the token belongs to another consumer', () => {
  /** An edge of `voice-core` with a trunk and a number, and a replica of `agency` with that edge's token. */
  function swapped() {
    const edge = new FakeEdge({ deliver: () => 204 });
    const db = new Database();
    db.trunks.set('mine', trunk());
    db.dids.set(number(9), { trunk_id: 'mine' });
    return { edge, db, replica: new Replica(edge, db, { consumer: 'agency' }) };
  }

  it('writes nothing where another consumer has trunks, and says so loudly', async () => {
    const { edge, replica } = swapped();
    edge.setTrunk('theirs', trunk());
    edge.setDid(number(1), { trunk_id: 'theirs' });
    replica.sync.start();
    await settle();
    expect(replica.sync.status()).toMatchObject({ state: 'failing', lastOutcome: 'wrong_consumer', synced: false });
    expect(replica.errors.map((e) => e.phase)).toEqual(['consumer']);
    expect(String(replica.errors[0]?.error)).toMatch(/belongs to consumer voice-core, not to agency/);
    expect(replica.logger.lines.some((l) => l.level === 'error' && /consumer/.test(l.message))).toBe(true);
    await pass(3 * CHECK);
    expect(writes(edge)).toEqual([]);
    expect(edge.trunkIds).toEqual(['theirs']);
    // Only a person can put this right, so there is no hurry.
    expect(edge.requests.length).toBeLessThan(60);
  });

  it('asks an edge for nothing but its health, also an empty one', async () => {
    const { edge, db, replica } = swapped();
    for (let i = 0; i < 20; i++) db.trunks.set(`t${i}`, trunk());
    replica.sync.start();
    await pass(3 * CHECK);
    expect(new Set(edge.log())).toEqual(new Set(['GET /v1/health']));
    expect(replica.sync.status()).toMatchObject({ state: 'failing', lastOutcome: 'wrong_consumer', synced: false });
    expect(new Set(replica.errors.map((e) => e.phase))).toEqual(new Set(['consumer']));
    expect(String(replica.errors[0]?.error)).toMatch(/belongs to consumer voice-core, not to agency/);
    expect(replica.results).toEqual([]);
  });

  describe('and the edge is an older one, whose health does not name the consumer', () => {
    /** `swapped`, without the field. */
    function older() {
      const { edge, db } = swapped();
      const fetch: typeof edge.fetch = async (...args) => {
        const response = await edge.fetch(...args);
        if (!String(args[0]).endsWith('/v1/health')) return response;
        const { consumer: _, ...health } = (await response.json()) as Record<string, unknown>;
        return new Response(JSON.stringify(health), { status: response.status, headers: response.headers });
      };
      return { edge, db, replica: new Replica(edge, db, { consumer: 'agency' }, { fetch }) };
    }

    it.each<[string, (edge: FakeEdge) => void]>([
      ['its trunks do', (edge) => edge.setTrunk('theirs', trunk())],
      ['its numbers do', (edge) => {
        edge.setTrunk('theirs', trunk());
        edge.setDid(number(1), { trunk_id: 'theirs' });
      }],
    ])('%s: nothing is written', async (_name, fill) => {
      const { edge, replica } = older();
      fill(edge);
      replica.sync.start();
      await pass(3 * CHECK);
      expect(writes(edge)).toEqual([]);
      expect(replica.sync.status()).toMatchObject({ state: 'failing', lastOutcome: 'wrong_consumer' });
    });

    it('it is empty: the first answers to a push end it, and nothing is deleted', async () => {
      const { edge, db, replica } = older();
      for (let i = 0; i < 40; i++) db.trunks.set(`t${i}`, trunk());
      replica.sync.start();
      await pass(3 * CHECK);
      expect(writes(edge).length).toBeLessThanOrEqual(16);
      expect(writes(edge).every((line) => line.startsWith('PUT /v1/trunks/'))).toBe(true);
      expect(replica.sync.status()).toMatchObject({ state: 'failing', lastOutcome: 'wrong_consumer' });
      expect(String(replica.errors[0]?.error)).toMatch(/trunk (mine|t\d+)/); // what the operator has to remove
      expect(replica.results).toEqual([]);
    });
  });

  it('is found by the answer to a push when the token changes after the look at the health', async () => {
    const { edge, db } = setUp();
    for (let i = 0; i < 40; i++) db.trunks.set(`t${i}`, trunk());
    const replica = new Replica(edge, db, {}, {
      fetch: async (url, init) => {
        const response = await edge.fetch(url, init);
        if (init?.method !== 'PUT') return response;
        const body = JSON.stringify({ ...((await response.json()) as object), consumer: 'agency' });
        return new Response(body, { status: response.status, headers: response.headers });
      },
    });
    replica.sync.start();
    await settle();
    expect(writes(edge).length).toBeLessThanOrEqual(16);
    expect(replica.sync.status().lastOutcome).toBe('wrong_consumer');
    expect(replica.results).toEqual([]);
  });

  it('two deployments with each other\'s token do not delete each other', async () => {
    const edges = [new FakeEdge({ consumer: 'agency', deliver: () => 204 }), new FakeEdge({ deliver: () => 204 })] as const;
    const names = ['voice-core', 'agency'] as const;
    const replicas = edges.map((edge, i) => {
      edge.setTrunk('live', trunk());
      const db = new Database();
      db.trunks.set('live', trunk({ cps: 1 }));
      return new Replica(edge, db, { consumer: names[i]! });
    });
    for (const r of replicas) r.sync.start();
    await pass(3 * CHECK);
    for (const edge of edges) expect(writes(edge)).toEqual([]);
  });

  it('is found by a look at the boot id, too, when the token is changed later', async () => {
    const { edge, db, replica, sync } = setUp();
    db.trunks.set('a', trunk());
    sync.start();
    await settle();
    expect(sync.status().state).toBe('synced');
    edge.fail({
      path: /health/,
      kind: 'answer',
      status: 200,
      times: Infinity,
      body: JSON.stringify({ ...(await replica.client.health()), consumer: 'agency' }),
    });
    edge.requests.length = 0;
    expect((await reported(sync.requestSync())).outcome).toBe('wrong_consumer');
    expect(edge.log()).toEqual(['GET /v1/health']);
  });

  it('works by itself once the token is right', async () => {
    const { edge, db } = swapped();
    edge.setTrunk('theirs', trunk());
    let token = edge.token;
    const right = new FakeEdge({ consumer: 'agency', token: 'right-token', deliver: () => 204 });
    const fixed = new Replica(edge, db, { consumer: 'agency' }, {
      token: () => token,
      fetch: (...args) => (token === 'right-token' ? right : edge).fetch(...args),
    });
    fixed.sync.start();
    await settle();
    token = 'right-token';
    await pass(MINUTE);
    expect(fixed.sync.status().state).toBe('synced');
    expect(right.trunkIds).toEqual(['mine']);
  });

  it.each([undefined, '', 'Voice Core', 7])('refuses %s as consumer', (consumer) => {
    const client = clientFor(new FakeEdge());
    const options = { client, consumer: consumer as string, source: async () => ({ trunks: [] }) };
    expect(() => new TrunkSync(options)).toThrow(GossipInputError);
  });
});

describe('somebody else changes what this process pushed', () => {
  async function synced(options = {}) {
    const context = setUp(options);
    context.db.trunks.set('a', trunk()).set('b', trunk());
    context.db.dids.set(number(1), { trunk_id: 'a' });
    context.sync.start();
    await settle();
    return context;
  }
  const notes = (replica: Replica, level = 'info') =>
    replica.logger.lines.filter((l) => l.level === level && /changed or deleted at the edge/.test(l.message));

  it.each([1, 2, 3, 4, 5])('two databases behind one consumer: both hear of it instead of fighting in silence (seed %i)', async (seed) => {
    vi.spyOn(Math, 'random').mockImplementation(random(seed));
    const { edge, replica: production } = await synced();
    const other = new Database();
    other.trunks.set('staging', trunk());
    other.dids.set(number(8), { trunk_id: 'staging' });
    const staging = new Replica(edge, other);
    staging.sync.start();
    // Only a find at four checks in a row is an alarm, and who checks more often finds less.
    await pass(24 * CHECK);
    for (const replica of [production, staging]) {
      expect(replica.errors.map((e) => e.phase)).toContain('conflict');
      expect(notes(replica, 'warn').length).toBeGreaterThan(0);
    }
    // And from then on the state says so, without a break.
    for (let i = 0; i < 100; i++) {
      await pass(MINUTE);
      for (const replica of [production, staging]) expect(replica.sync.status()).toMatchObject({ state: 'degraded', contested: true });
    }
    await staging.sync.stop();
    await pass(4 * CHECK);
    expect(production.sync.status()).toMatchObject({ state: 'synced', contested: false });
    expect(edge.trunkIds).toEqual(['a', 'b']);
  });

  it.each<[string, (edge: FakeEdge) => void]>([
    ['a trunk is deleted', (edge) => edge.removeTrunk('b')],
    ['a trunk is changed', (edge) => edge.setTrunk('b', trunk({ cps: 1 }))],
    ['a password is changed', (edge) => edge.setTrunk('b', trunk({ auth: { mode: 'digest', username: 'acct-1', password: 'other' } }))],
    ['a number is deleted', (edge) => edge.removeDid(number(1))],
    ['a number is changed', (edge) => edge.setDid(number(1), { trunk_id: 'b' })],
  ])('%s: noted when it is repaired, an error at the fourth check in a row', async (_name, meddle) => {
    const { edge, replica, sync } = await synced();
    for (const times of [1, 2, 3]) {
      meddle(edge);
      await pass(CHECK);
      expect(sync.status().state).toBe('synced');
      expect(notes(replica)).toHaveLength(times);
      expect(replica.errors).toEqual([]);
    }
    meddle(edge);
    await pass(CHECK);
    expect(replica.errors.map((e) => e.phase)).toEqual(['conflict']);
    expect(JSON.stringify([replica.logger.lines, String(replica.errors[0]?.error)])).not.toContain(number(1));
    expect(sync.status().state).toBe('degraded');
    await pass(2 * CHECK);
    expect(sync.status().state).toBe('synced');
  });

  it('a check that finds nothing begins the count again', async () => {
    const { edge, replica } = await synced();
    for (let i = 0; i < 4; i++) {
      for (let find = 0; find < 3; find++) {
        edge.removeTrunk('b');
        await pass(CHECK);
      }
      await pass(CHECK);
    }
    expect(notes(replica).length).toBeGreaterThanOrEqual(8);
    expect(replica.errors).toEqual([]);
  });

  it.each<[string, (db: Database) => void]>([
    ['a trunk is disabled', (db) => void db.trunks.delete('a')],
    ['a trunk is changed', (db) => void db.trunks.set('a', trunk({ cps: 1 }))],
    ['a number is moved', (db) => void db.dids.set(number(1), { trunk_id: 'b' })],
    ['a number is taken out', (db) => void db.dids.delete(number(1))],
  ])('%s at one replica and it is taken back at another, ten times: no error, no warning', async (_name, change) => {
    const { edge, db, replica, sync } = await synced();
    const second = new Replica(edge, db);
    second.sync.start();
    await settle();
    db.dids.set(number(2), { trunk_id: 'b' });
    for (let i = 0; i < 10; i++) {
      change(db);
      await reported(sync.requestSync());
      await pass(20_000);
      db.trunks.set('a', trunk());
      db.dids.set(number(1), { trunk_id: 'a' });
      await reported(second.sync.requestSync());
      await pass(20_000);
    }
    expect(edge.trunk('a')?.cps).toBe(5);
    expect(edge.numbers).toEqual({ [number(1)]: 'a', [number(2)]: 'b' });
    for (const r of [replica, second]) {
      expect(r.errors).toEqual([]);
      expect(notes(r, 'warn')).toEqual([]);
      expect(r.sync.status().contested).toBe(false);
    }
  });

  it('an edit that is taken back just before a check is no fight either', async () => {
    const { edge, db, replica, sync } = await synced();
    const second = new Replica(edge, db, { checkIntervalMs: 24 * 60 * MINUTE });
    second.sync.start();
    await settle();
    for (let i = 0; i < 12; i++) {
      // Every other check of the first replica finds the trunk gone, with an unchanged source.
      if (i % 2 === 0) {
        db.trunks.delete('b');
        await reported(second.sync.requestSync());
        db.trunks.set('b', trunk());
      }
      await pass(sync.status().nextRunAt!.getTime() - Date.now() + 1);
    }
    expect(edge.trunkIds).toEqual(['a', 'b']);
    expect(notes(replica).length).toBeGreaterThanOrEqual(5);
    expect(replica.errors).toEqual([]);
  });

  it('is not counted when the application asks while a check is on its way', async () => {
    const { edge, replica, sync } = await synced();
    // The check joins with the request, and what it finds may be an edit that was just taken back.
    edge.onRequest = (r) => void (r.path === '/v1/health' && sync.requestSync());
    for (let i = 0; i < 5; i++) {
      edge.removeTrunk('b');
      await pass(sync.status().nextRunAt!.getTime() - Date.now() + 1);
      expect(edge.trunkIds).toEqual(['a', 'b']);
    }
    expect(replica.errors).toEqual([]);
  });

  it('is not counted when a dial finds the trunk missing', async () => {
    const { edge, replica } = await synced();
    const request = { to: number(5), from: number(1), trunk_id: 'b', stream_url: 'wss://voice.example.com/media' };
    for (let i = 0; i < 5; i++) {
      edge.removeTrunk('b');
      await expect(replica.client.calls.create(request)).rejects.toMatchObject({ code: 'not_found' });
      await pass(11_000);
      expect(edge.trunkIds).toEqual(['a', 'b']);
    }
    expect(replica.errors).toEqual([]);
  });

  it('is not counted when the application asked for the run', async () => {
    const { edge, replica, sync } = await synced();
    for (let i = 0; i < 5; i++) {
      edge.removeTrunk('b');
      await reported(sync.requestSync());
    }
    expect(edge.trunkIds).toEqual(['a', 'b']);
    expect(replica.errors).toEqual([]);
  });

  it.each([
    [500, 'internal_error'],
    [429, 'rate_limited'],
  ] as const)('one change that takes several tries to repair (%i) is one change', async (status, code) => {
    const { edge, db, replica, sync } = setUp();
    db.trunks.set('main', trunk());
    db.trunks.set('b', trunk({ host: 'b.example.com' }));
    db.dids.set(number(1), { trunk_id: 'main' });
    sync.start();
    await settle();
    edge.setTrunk('main', trunk({ cps: 1 }));
    edge.setDid(number(1), { trunk_id: 'b' });
    edge.fail({ method: 'PUT', kind: 'answer', status, code, times: 6 });
    void sync.requestSync();
    await pass(CHECK);
    expect(edge.trunk('main')?.cps).toBe(5);
    expect(edge.numbers).toEqual({ [number(1)]: 'main' });
    expect(replica.errors.filter((e) => e.phase === 'conflict')).toEqual([]);
    expect(sync.status()).toMatchObject({ state: 'synced', contested: false });
  });

  it('an edge restart, an edit and a deletion by another replica are not somebody else', async () => {
    const { edge, db, replica, sync } = await synced();
    const second = new Replica(edge, db);
    second.sync.start();
    await settle();
    for (let i = 0; i < 3; i++) {
      db.trunks.set('b', trunk({ cps: 1 + i, auth: { mode: 'digest', username: 'acct-1', password: `pw-${i}` } }));
      await reported(sync.requestSync());
      await reported(second.sync.requestSync());
      db.trunks.delete('b');
      await reported(second.sync.requestSync());
      await reported(sync.requestSync());
      edge.restart();
      sync.handleCallback(edge.edgeStarted());
      await pass(CHECK);
    }
    for (const r of [replica, second]) {
      expect(notes(r, 'warn')).toEqual([]);
      expect(r.errors).toEqual([]);
    }
  });
});

describe('the log', () => {
  it('calls a deletion a deletion, with the id', async () => {
    const { db, replica, sync } = setUp();
    db.trunks.set('a', trunk()).set('b', trunk());
    db.dids.set(number(1), { trunk_id: 'a' }).set(number(2), { trunk_id: 'b' });
    sync.start();
    await settle();
    db.trunks.delete('a');
    db.dids.delete(number(1));
    replica.logger.lines.length = 0;
    await reported(sync.requestSync());
    const lines = replica.logger.lines.filter((l) => l.level === 'info').map((l) => [l.message, l.fields['kind'], l.fields['id']]);
    expect(lines).toContainEqual(['gossip: deleted', 'trunk', 'a']);
    expect(lines).toContainEqual(['gossip: deleted', 'did', '+91***01']);
  });

  it('has a few lines for a full push, however many items there are', async () => {
    const { db, edge, replica, sync } = setUp();
    db.trunks.set('a', trunk());
    for (let i = 0; i < 500; i++) db.dids.set(number(i), { trunk_id: 'a' });
    sync.start();
    await settle();
    const loud = () => replica.logger.lines.filter((l) => l.level !== 'debug');
    expect(loud().length).toBeLessThan(5);
    expect(loud()).toContainEqual({
      level: 'info',
      message: 'gossip: sync complete',
      fields: expect.objectContaining({ pushed: 501, deleted: 0, problems: 0, boot_id: edge.bootId }),
    });
    expect(replica.logger.lines.filter((l) => l.level === 'debug' && l.message === 'gossip: synced')).toHaveLength(501);

    // The same when something is wrong with all of them.
    edge.dns.set('gone.example.com', []);
    edge.restart();
    replica.logger.lines.length = 0;
    db.trunks.set('a', trunk({ host: 'gone.example.com' }));
    await reported(sync.requestSync());
    expect(loud().length).toBeLessThan(20);
    expect(loud()).toContainEqual(expect.objectContaining({ fields: expect.objectContaining({ problems: 501 }) }));
    // A check that changes nothing has nothing to say.
    replica.logger.lines.length = 0;
    await reported(sync.requestSync());
    expect(loud()).toEqual([]);
  });
});
