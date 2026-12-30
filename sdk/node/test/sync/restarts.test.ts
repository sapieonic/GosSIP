import { beforeEach, describe, expect, it, vi } from 'vitest';
import { TrunkSync } from '../../src/index.js';
import { FakeEdge, newId } from '../../src/testing/index.js';
import { clientFor, number, trunk } from '../support.js';
import { CHECK, Database, gate, MINUTE, pass, Replica, reported, settle, setUp } from './support.js';

beforeEach(() => void vi.useFakeTimers());

/** An application with one trunk and one number, already in sync. */
async function synced(options: Parameters<typeof setUp>[0] = {}) {
  const context = setUp(options);
  context.db.trunks.set('main', trunk());
  context.db.dids.set(number(1), { trunk_id: 'main' });
  context.sync.start();
  await settle();
  expect(context.sync.status().state).toBe('synced');
  context.edge.requests.length = 0;
  return context;
}

describe('the application starts', () => {
  it('pushes everything when the edge is up, trunks before numbers', async () => {
    const { edge, db, replica, sync } = setUp();
    db.trunks.set('a', trunk()).set('b', trunk({ host: 'b.example.com' }));
    db.dids.set(number(1), { trunk_id: 'a' }).set(number(2), { trunk_id: 'b' });
    expect(sync.status().state).toBe('stopped');
    sync.start();
    expect(sync.status()).toMatchObject({ state: 'starting', synced: false, running: true });
    await settle();
    const puts = edge.log('PUT');
    expect(puts.slice(0, 2).sort()).toEqual(['PUT /v1/trunks/a', 'PUT /v1/trunks/b']);
    expect(puts.slice(2).sort()).toEqual([`PUT /v1/dids/${number(1)}`, `PUT /v1/dids/${number(2)}`]);
    expect(sync.status()).toMatchObject({
      state: 'synced',
      synced: true,
      bootId: edge.bootId,
      lastOutcome: 'complete',
      counts: { synced: 4 },
      problems: [],
    });
    expect(replica.boots).toEqual([]);
  });

  it('keeps trying while the edge is not up yet, with growing waits up to a limit', async () => {
    const { edge, db, sync } = setUp();
    db.trunks.set('main', trunk());
    edge.down();
    sync.start();
    await pass(20 * MINUTE);
    expect(sync.status()).toMatchObject({ state: 'failing', lastOutcome: 'unreachable', synced: false });
    const failures = sync.status().consecutiveFailures;
    // Every 15 to 30 s once the wait has grown.
    expect(failures).toBeGreaterThan(20 * 2);
    expect(failures).toBeLessThan(20 * 4 + 10);
    expect(db.reads).toBe(0);
    edge.up();
    await pass(30_000);
    expect(edge.trunkIds).toEqual(['main']);
    expect(sync.status().state).toBe('synced');
  });

  it('changes nothing on an edge that already has everything (live calls go on)', async () => {
    const { edge, db, sync } = await synced();
    await sync.stop();
    const before = edge.trunk('main');
    const next = new Replica(edge, db);
    next.sync.start();
    await settle();
    // The new process cannot know which password the edge has, so it pushes once.
    expect(edge.log('PUT')).toEqual(['PUT /v1/trunks/main']);
    expect(edge.replacements).toBe(0);
    expect(edge.trunk('main')).toEqual(before);
  });

  it('several replicas at once agree without replacing anything', async () => {
    const edge = new FakeEdge();
    const db = new Database();
    for (let i = 0; i < 10; i++) {
      db.trunks.set(`t${i}`, trunk({ host: `t${i}.example.com` }));
      db.dids.set(number(i), { trunk_id: `t${i}` });
    }
    const replicas = [1, 2, 3].map(() => new Replica(edge, db));
    for (const r of replicas) r.sync.start();
    await settle();
    expect(edge.trunkIds).toHaveLength(10);
    expect(Object.keys(edge.numbers)).toHaveLength(10);
    expect(edge.replacements).toBe(0);
    for (const r of replicas) expect(r.sync.status().state).toBe('synced');
  });

  it('a rolling deploy with a new password ends with the new password', async () => {
    const { edge, db, sync } = await synced();
    // The old replica still runs while the new one starts; both read the same table.
    db.trunks.set('main', trunk({ auth: { mode: 'digest', username: 'acct-1', password: 'pw-two' } }));
    const next = new Replica(edge, db);
    next.sync.start();
    await settle();
    await pass(2 * CHECK);
    await sync.stop();
    expect(edge.trunkConfig('main')?.auth.password).toBe('pw-two');
    expect(edge.replacements).toBe(1);
  });

  it('reports a restart that happened while the application was down', async () => {
    const old = newId('boot');
    const { edge, replica, sync } = setUp({ lastBootId: old });
    sync.start();
    await settle();
    expect(replica.boots).toEqual([[old, edge.bootId]]);
  });
});

describe('the edge restarts', () => {
  it('pushes everything again on edge-started', async () => {
    const { edge, replica, sync } = await synced();
    const old = edge.bootId;
    edge.restart();
    expect(sync.handleCallback(edge.edgeStarted())).toBe(true);
    await settle();
    expect(edge.log()).toEqual([
      'GET /v1/health',
      'GET /v1/trunks',
      'GET /v1/dids',
      'PUT /v1/trunks/main',
      `PUT /v1/dids/${number(1)}`,
    ]);
    expect(replica.boots).toEqual([[old, edge.bootId]]);
    expect(sync.status()).toMatchObject({ state: 'synced', bootId: edge.bootId });
  });

  it('recovers through the safety check when no message comes', async () => {
    const { edge, sync } = await synced();
    edge.restart();
    await pass(CHECK);
    expect(edge.trunkIds).toEqual(['main']);
    expect(sync.status().bootId).toBe(edge.bootId);
  });

  it('recovers when any answer of the client shows the new boot id', async () => {
    const { edge, replica } = await synced();
    edge.restart();
    await replica.client.calls.get(newId('call')).catch(() => {});
    await settle();
    expect(edge.trunkIds).toEqual(['main']);
  });

  it('believes the health answer, not the message', async () => {
    const { edge, replica, sync } = await synced();
    // A message of a process that is gone, or that somebody replayed.
    expect(sync.handleCallback(edge.edgeStarted(newId('boot')))).toBe(true);
    await settle();
    expect(edge.log()).toEqual(['GET /v1/health']);
    expect(replica.boots).toEqual([]);
    // One that says what is known already is not worth a request.
    sync.handleCallback(edge.edgeStarted());
    sync.noteBootId('not a boot id');
    await settle();
    expect(edge.log()).toHaveLength(1);
  });

  it('ignores other callbacks', async () => {
    const { edge, sync } = await synced();
    expect(sync.handleCallback({ event: 'unknown', name: 'x', event_id: undefined, body: {} })).toBe(false);
    await settle();
    expect(edge.log()).toEqual([]);
  });

  it('does not claim to have handled it before start or after stop, so that another replica gets it', async () => {
    const { edge, db, sync } = await synced();
    expect(sync.handleCallback(edge.edgeStarted())).toBe(true);
    const stopped = sync.stop();
    expect(sync.handleCallback(edge.edgeStarted())).toBe(false);
    await stopped;
    expect(sync.handleCallback(edge.edgeStarted())).toBe(false);
    expect(new Replica(edge, db).sync.handleCallback(edge.edgeStarted())).toBe(false);
    sync.start();
    expect(sync.handleCallback(edge.edgeStarted())).toBe(true);
  });

  it('is fine when only one of the replicas gets the message', async () => {
    const { edge, db, sync } = await synced();
    const other = new Replica(edge, db);
    other.sync.start();
    await settle();
    edge.restart();
    sync.handleCallback(edge.edgeStarted());
    await settle();
    // The other one finds out by its check and does not have to change anything.
    await pass(CHECK);
    expect(other.sync.status()).toMatchObject({ state: 'synced', bootId: edge.bootId });
    expect(edge.replacements).toBe(0);
  });

  it('starts over when the edge restarts in the middle of a run', async () => {
    const { edge, db, replica, sync } = await synced();
    for (let i = 0; i < 8; i++) db.trunks.set(`t${i}`, trunk({ host: `t${i}.example.com` }));
    const old = edge.bootId;
    let puts = 0;
    edge.onRequest = (r) => {
      if (r.method === 'PUT' && ++puts === 4) edge.restart();
    };
    const report = await reported(sync.requestSync());
    expect(report).toMatchObject({ outcome: 'complete', bootId: edge.bootId, problems: 0 });
    expect(edge.trunkIds).toHaveLength(9);
    expect(replica.boots).toEqual([[old, edge.bootId]]);
    // The failed requests to the dead process are not held against the items.
    expect(sync.status().counts.synced).toBe(10);
  });

  it('two restarts within seconds end on the last one', async () => {
    const { edge, replica, sync } = await synced();
    const first = edge.bootId;
    edge.restart();
    const message = edge.edgeStarted();
    const third = edge.restart();
    sync.handleCallback(edge.edgeStarted());
    sync.handleCallback(message);
    await settle();
    expect(replica.boots).toEqual([[first, third]]);
    expect(edge.trunkIds).toEqual(['main']);
    expect(edge.log('PUT')).toHaveLength(2);
  });

  it('survives a crash loop and settles when the edge does', async () => {
    const { edge, replica, sync } = await synced();
    edge.onRequest = (r) => {
      if (r.method === 'PUT') edge.restart();
    };
    edge.restart();
    sync.handleCallback(edge.edgeStarted());
    await pass(MINUTE);
    // Backing off, not spinning.
    expect(edge.requests.length).toBeLessThan(400);
    expect(sync.status()).toMatchObject({ state: 'failing', lastOutcome: 'edge_error' });
    edge.onRequest = undefined;
    await pass(MINUTE);
    expect(sync.status()).toMatchObject({ state: 'synced', bootId: edge.bootId });
    expect(edge.trunkIds).toEqual(['main']);
    expect(replica.boots.at(-1)?.[1]).toBe(edge.bootId);
  });

  it('a hint ends the wait of a failed run early', async () => {
    const { edge, sync } = await synced();
    edge.down();
    void sync.requestSync();
    await pass(10 * MINUTE);
    expect(sync.status().state).toBe('failing');
    edge.restart();
    sync.handleCallback(edge.edgeStarted());
    await settle();
    expect(sync.status().state).toBe('synced');
    expect(edge.trunkIds).toEqual(['main']);
  });

  it('syncs while the edge drains, and shows it', async () => {
    const health = vi.fn();
    const { edge, db, sync } = await synced({ onHealth: health });
    edge.draining = true;
    db.trunks.set('main', trunk({ max_channels: 3 }));
    await reported(sync.requestSync());
    expect(edge.trunk('main')?.max_channels).toBe(3);
    expect(sync.status().draining).toBe(true);
    expect(health).toHaveBeenLastCalledWith(expect.objectContaining({ status: 'draining' }));
  });

  it('a dial to a trunk the edge lost asks for a sync, but not for every dial', async () => {
    const { edge, replica } = await synced();
    const dial = (id: string) =>
      replica.client.calls
        .create({ to: number(2), from: number(1), trunk_id: id, stream_url: 'wss://voice.example.com/m' })
        .catch(() => {});
    edge.removeDid(number(1));
    edge.removeTrunk('main');
    await dial('main');
    await settle();
    expect(edge.trunkIds).toEqual(['main']);
    edge.requests.length = 0;
    // A trunk nobody has.
    for (let i = 0; i < 50; i++) await dial('nobody');
    await pass(9_000);
    expect(edge.log('GET')).toEqual([]);
    await pass(2_000);
    expect(edge.log('GET')).toEqual(['GET /v1/health', 'GET /v1/trunks', 'GET /v1/dids']);
  });

  it.each(['after the failure', 'also just before it', 'also while it happens'])('dials do not shorten the back-off of an edge in trouble: %s', async (when) => {
    const { edge, replica, sync } = await synced();
    const dial = () =>
      replica.client.calls
        .create({ to: number(2), from: number(1), trunk_id: 'nobody', stream_url: 'wss://voice.example.com/m' })
        .catch(() => {});
    if (when === 'also just before it') {
      await dial();
      await settle();
      await dial(); // too soon after the first: it waits for its turn
    }
    if (when === 'also while it happens') {
      edge.onRequest = (r) => {
        if (r.method === 'PUT') void dial();
      };
    }
    edge.fail({ method: 'PUT', kind: 'answer', status: 503, code: 'capacity_exceeded', retryAfterS: 60 });
    edge.restart();
    sync.handleCallback(edge.edgeStarted());
    await settle();
    expect(sync.status().state).toBe('failing');
    edge.requests.length = 0;
    for (let i = 0; i < 59; i++) {
      await dial();
      await pass(1_000);
    }
    expect(edge.log('GET')).toEqual([]);
    await pass(5_000);
    expect(edge.trunkIds).toEqual(['main']);
    expect(edge.numbers).toEqual({ [number(1)]: 'main' });
  });
});

describe('both restart', () => {
  it('an application that dies in the middle of a push leaves nothing behind that the next one does not find', async () => {
    const { edge, db, sync } = await synced();
    for (let i = 2; i < 12; i++) {
      db.trunks.set(`t${i}`, trunk());
      db.dids.set(number(i), { trunk_id: `t${i}` });
    }
    db.trunks.delete('main');
    db.dids.delete(number(1));
    let writes = 0;
    edge.onRequest = (r) => {
      if (r.method !== 'GET' && ++writes === 5) void sync.stop();
    };
    void sync.requestSync().catch(() => {});
    await settle();
    expect(edge.trunkIds).toContain('main');
    expect(Object.keys(edge.numbers).length).toBeLessThan(10);
    edge.onRequest = undefined;
    db.trunks.delete('t2'); // was pushed already, or is about to be
    db.dids.delete(number(2));
    new Replica(edge, db).sync.start();
    await settle();
    expect(edge.trunkIds).toEqual([...db.trunks.keys()].sort());
    expect(Object.keys(edge.numbers).sort()).toEqual([...db.dids.keys()].sort());
  });

  it.each(['application first', 'edge first'])('%s', async (order) => {
    const { edge, db, sync } = await synced();
    edge.down();
    await sync.stop();
    const next = new Replica(edge, db);
    if (order === 'application first') {
      next.sync.start();
      await pass(MINUTE);
      edge.restart();
      next.sync.handleCallback(edge.edgeStarted());
    } else {
      edge.restart();
      await pass(MINUTE);
      next.sync.start();
    }
    await settle();
    expect(edge.trunkIds).toEqual(['main']);
    expect(edge.numbers).toEqual({ [number(1)]: 'main' });
    expect(next.sync.status().state).toBe('synced');
  });
});

describe('the network is split', () => {
  it('recovers without a push when the edge kept running', async () => {
    const { edge, replica, sync } = await synced();
    edge.down();
    await pass(3 * CHECK);
    expect(sync.status().state).toBe('failing');
    expect(replica.errors.every((e) => e.phase === 'edge')).toBe(true);
    edge.up();
    await pass(30_000);
    expect(sync.status().state).toBe('synced');
    expect(edge.log('PUT')).toEqual([]);
    expect(replica.boots).toEqual([]);
  });

  it('a message that gets through while the control API does not is not lost', async () => {
    const { edge, sync } = await synced();
    edge.restart();
    edge.down();
    sync.handleCallback(edge.edgeStarted());
    await pass(MINUTE);
    expect(sync.status().state).toBe('failing');
    edge.up();
    await pass(30_000);
    expect(edge.trunkIds).toEqual(['main']);
  });

  it('an edit made during the split arrives afterwards', async () => {
    const { edge, db, sync } = await synced();
    edge.down();
    db.trunks.set('main', trunk({ cps: 1 }));
    expect((await reported(sync.requestSync())).outcome).toBe('unreachable');
    await pass(MINUTE);
    edge.up();
    await pass(30_000);
    expect(edge.trunk('main')?.cps).toBe(1);
  });

  it('a connection that hangs times out', async () => {
    const { edge, db, sync } = await synced();
    db.trunks.set('main', trunk({ cps: 1 }));
    edge.fail({ kind: 'hang' });
    expect((await reported(sync.requestSync(), 10_000)).outcome).toBe('unreachable');
    await pass(2_000);
    expect(edge.trunk('main')?.cps).toBe(1);
  });
});

describe('the safety check', () => {
  it('asks and changes nothing when all is well', async () => {
    const { edge, sync } = await synced();
    await pass(60 * MINUTE);
    expect(edge.log('PUT')).toEqual([]);
    expect(edge.log('DELETE')).toEqual([]);
    const checks = edge.log().filter((l) => l === 'GET /v1/health').length;
    // Every 3:45 to 5 minutes.
    expect(checks).toBeGreaterThanOrEqual(12);
    expect(checks).toBeLessThanOrEqual(16);
    expect(sync.status().nextRunAt!.getTime()).toBeGreaterThan(Date.now());
  });

  it('never keeps the process alive', async () => {
    vi.useRealTimers();
    const timers: NodeJS.Timeout[] = [];
    const real = globalThis.setTimeout;
    const spy = vi.spyOn(globalThis, 'setTimeout').mockImplementation(((...args: Parameters<typeof setTimeout>) => {
      const timer = real(...args);
      timers.push(timer);
      return timer;
    }) as typeof setTimeout);
    try {
      const { db, sync } = setUp();
      db.trunks.set('main', trunk());
      sync.start();
      await sync.requestSync();
      await new Promise((resolve) => setImmediate(resolve));
      expect(sync.status().nextRunAt).toBeDefined();
      expect(timers.length).toBeGreaterThan(0);
      expect(timers.every((t) => !t.hasRef())).toBe(true);
    } finally {
      spy.mockRestore();
    }
  });
});

describe('stop', () => {
  it('waits for the request on its way and leaves nothing behind', async () => {
    const { edge, db, sync } = await synced();
    const held = gate();
    db.trunks.set('main', trunk({ cps: 1 })).set('second', trunk());
    edge.onRequest = async (r) => {
      if (r.method === 'PUT') await held.wait;
    };
    const waiting = sync.requestSync();
    await settle();
    let stopped = false;
    const stopping = sync.stop().then(() => (stopped = true));
    await settle();
    expect(stopped).toBe(false);
    held.open();
    await settle();
    await stopping;
    expect((await waiting).outcome).toBe('stopped');
    expect(edge.trunk('main')?.cps).toBe(1);
    expect(vi.getTimerCount()).toBe(0);
    expect(sync.status()).toMatchObject({ state: 'stopped', running: false, nextRunAt: undefined });
    const requests = edge.requests.length;
    edge.restart();
    sync.handleCallback(edge.edgeStarted());
    expect((await sync.requestSync()).outcome).toBe('stopped');
    await pass(3 * CHECK);
    expect(edge.requests).toHaveLength(requests);

    // And it can go on.
    sync.start();
    await settle();
    expect(edge.trunkIds).toEqual(['main', 'second']);
  });

  it('ends also when the token function hangs', async () => {
    let hangs = false;
    const db = new Database();
    const edge = new FakeEdge();
    db.trunks.set('main', trunk());
    const client = clientFor(edge, { token: () => (hangs ? new Promise<string>(() => {}) : edge.token) });
    const sync = new TrunkSync({ client, consumer: edge.consumer, source: async () => db.read() });
    // At its first request, and with a change under way.
    for (const phase of ['GET', 'PUT']) {
      edge.onRequest = (r) => void (phase === 'PUT' && r.path.startsWith('/v1/dids') && (hangs = true));
      hangs = phase === 'GET';
      sync.start();
      await pass(1_000);
      let stopped = false;
      void sync.stop().then(() => (stopped = true));
      await pass(10_000);
      expect(stopped).toBe(true);
      expect(edge.log('PUT')).toEqual([]);
    }
  });

  it('does not wait for a source, a lock or a back-off', async () => {
    const never = () => new Promise<never>(() => {});
    for (const options of [{ source: never }, { lock: { acquire: never } }]) {
      const { sync } = setUp(options);
      sync.start();
      await settle();
      expect(sync.status().running).toBe(true);
      await sync.stop();
    }
    const { edge, sync } = setUp();
    edge.down();
    sync.start();
    await settle();
    await sync.stop();
    expect(vi.getTimerCount()).toBe(0);
  });

  it('followed at once by start begins a new push', async () => {
    const { edge, sync } = await synced();
    void sync.requestSync();
    void sync.stop();
    edge.restart();
    sync.start();
    sync.start();
    await settle();
    expect(edge.trunkIds).toEqual(['main']);
    expect(sync.status().state).toBe('synced');
  });
});
