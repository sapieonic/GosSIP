// Cases in which one line of the sync decides, and every other test would pass without it.
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { clientFor, number, recordingLogger, trunk } from '../support.js';
import { CHECK, Database, gate, pass, Replica, reported, settle, setUp } from './support.js';

beforeEach(() => void vi.useFakeTimers());

const digest = (password: string) => ({ mode: 'digest', username: 'acct-1', password }) as const;

/** An application with one trunk and one number, already in sync, that sends one request at a time. */
async function synced() {
  const context = setUp({ concurrency: 1 });
  context.db.trunks.set('main', trunk());
  context.db.dids.set(number(1), { trunk_id: 'main' });
  context.sync.start();
  await settle();
  context.edge.requests.length = 0;
  return context;
}

const more = (db: Database, n: number) => {
  for (let i = 0; i < n; i++) db.trunks.set(`t${i}`, trunk({ host: `t${i}.example.com` }));
};

describe('a run', () => {
  it('ends at the first request that finds nobody listening', async () => {
    const { edge, db, sync } = await synced();
    more(db, 5);
    let refused = 0;
    edge.fail({ method: 'PUT', kind: 'refuse', times: Infinity });
    const client = clientFor(edge, {
      logger: recordingLogger(),
      fetch: (url, init) => {
        if (init?.method === 'PUT') refused++;
        return edge.fetch(url, init);
      },
    });
    await sync.stop();
    const other = new Replica(edge, db, { client, concurrency: 1 });
    other.sync.start();
    await settle();
    expect(refused).toBe(1);
    expect(other.sync.status().lastOutcome).toBe('unreachable');
  });

  it('goes on after two lost answers when the third request is answered, whatever the answer', async () => {
    const { edge, db, sync } = await synced();
    more(db, 9);
    const answers = ['lost', 'lost', 'ok', 'lost', 'lost', 'refused', 'lost', 'lost', 'ok'];
    for (const [i, answer] of answers.entries()) {
      const path = new RegExp(`trunks/t${i}$`);
      if (answer === 'lost') edge.fail({ path, kind: 'lose_response' });
      if (answer === 'refused') edge.fail({ path, kind: 'answer', status: 422, code: 'invalid_trunk_host' });
    }
    expect(await reported(sync.requestSync())).toMatchObject({ outcome: 'complete', pushed: 2, problems: 7 });
    expect(edge.trunkIds).toHaveLength(9);
  });

  it('reads the source again after a change whose answer was lost, as it may have been made', async () => {
    const { edge, db, sync } = await synced();
    db.trunks.set('main', trunk({ cps: 1 }));
    edge.fail({ method: 'PUT', kind: 'lose_response' });
    edge.onRequest = (r) => void (r.method === 'PUT' && db.trunks.set('main', trunk({ cps: 2 })));
    await reported(sync.requestSync());
    expect(edge.trunk('main')?.cps).toBe(2);
  });

  it('a password whose PUT got lost and was then taken back is not taken for somebody else\'s', async () => {
    const { edge, db, replica, sync } = await synced();
    for (const [i, password] of ['pw-two', 'pw-three'].entries()) {
      db.trunks.set('main', trunk({ auth: digest(password) }));
      edge.fail({ method: 'PUT', kind: 'lose_response' });
      await reported(sync.requestSync());
      db.trunks.set('main', trunk());
      await reported(sync.requestSync(), 1);
      expect(edge.trunkConfig('main')?.auth.password).toBe(trunk().auth.password);
      expect(edge.replacements).toBe(2 * i + 2);
    }
    expect(replica.errors.filter((e) => e.phase === 'conflict')).toEqual([]);
    expect(replica.logger.lines.filter((l) => /somebody else/.test(l.message))).toEqual([]);
  });

  it('the same for a number that was moved and moved back', async () => {
    const { edge, db, replica, sync } = await synced();
    more(db, 1);
    await reported(sync.requestSync());
    for (let i = 0; i < 2; i++) {
      db.dids.set(number(1), { trunk_id: 't0' });
      edge.fail({ method: 'PUT', kind: 'lose_response' });
      await reported(sync.requestSync());
      db.dids.set(number(1), { trunk_id: 'main' });
      await reported(sync.requestSync());
      expect(edge.numbers).toEqual({ [number(1)]: 'main' });
    }
    expect(replica.logger.lines.filter((l) => /somebody else/.test(l.message))).toEqual([]);
  });

  it('that fails is made up for with everything it was asked to do', async () => {
    const { edge, sync } = await synced();
    edge.down();
    expect((await reported(sync.requestSync({ force: true }))).outcome).toBe('unreachable');
    edge.up();
    await pass(2_000);
    // The same process is back, and only `force` pushes what it already has.
    expect(edge.log('PUT')).toEqual(['PUT /v1/trunks/main']);
  });
});

it('a number may use a trunk that somebody else looks after, when nothing unknown is deleted', async () => {
  const { edge, db, sync } = setUp({ deleteUnknown: false });
  edge.setTrunk('theirs', trunk());
  db.trunks.set('main', trunk({ host: 'b.example.com' }));
  db.dids.set(number(1), { trunk_id: 'theirs' });
  sync.start();
  expect(await reported(sync.requestSync())).toMatchObject({ outcome: 'complete', problems: 0 });
  expect(edge.numbers).toEqual({ [number(1)]: 'theirs' });
});

describe('a restart of the edge during a run', () => {
  it('ends the requests to the old process at once, and says nothing bad about their items', async () => {
    const { edge, db, replica, sync } = await synced();
    more(db, 1);
    edge.fail({ method: 'PUT', kind: 'hang' });
    const report = sync.requestSync();
    await settle();
    expect(edge.log('PUT')).toHaveLength(1);
    edge.restart();
    await replica.client.health(); // from anywhere in the application
    // No time passes, so nothing waited for a time-out.
    expect(await reported(report)).toMatchObject({ outcome: 'complete', bootId: edge.bootId, problems: 0 });
    expect(edge.trunkIds).toHaveLength(2);
    expect(replica.results.filter((r) => r.status === 'failed')).toEqual([]);
  });

  it('is seen when the health answer of the old process comes after an answer of the new one', async () => {
    const { edge, db, sync } = await synced();
    await sync.stop();
    const slow = gate();
    let healths = 0;
    const replica = new Replica(edge, db, {}, {
      fetch: async (url, init) => {
        const response = await edge.fetch(url, init);
        if (String(url).endsWith('/v1/health') && ++healths === 1) await slow.wait;
        return response;
      },
    });
    replica.sync.start();
    await settle();
    const old = edge.bootId;
    edge.restart();
    await replica.client.trunks.list();
    slow.open();
    await settle();
    expect(replica.sync.status()).toMatchObject({ state: 'synced', bootId: edge.bootId });
    expect(edge.trunkIds).toEqual(['main']);
    // It never took the old process for the current one.
    expect(replica.boots).toEqual([]);
    expect(replica.results.every((r) => r.bootId !== old)).toBe(true);
  });

  it('is not missed when its message comes while the run is asking for the boot id', async () => {
    const { edge, sync } = await synced();
    const slow = gate();
    edge.onRequest = () => slow.wait;
    void sync.requestSync();
    await settle();
    sync.handleCallback(edge.edgeStarted());
    edge.onRequest = undefined;
    slow.open();
    await settle();
    // Looks once more, which costs one request.
    expect(edge.log().filter((r) => r.endsWith('/health'))).toHaveLength(2);
    expect(edge.log('PUT')).toEqual([]);
  });
});

describe('a trunk that another replica pushed with other addresses', () => {
  it('is left alone, as it is the name server that changed', async () => {
    const { edge, db, sync } = await synced();
    const other = new Replica(edge, db);
    edge.dns.set('sip.carrier.example.com', ['203.0.113.77']);
    other.sync.start();
    await settle();
    expect(edge.replacements).toBe(1);
    await other.sync.stop();
    edge.requests.length = 0;
    await reported(sync.requestSync());
    await pass(3 * CHECK);
    // Not even a PUT that changes nothing: with the next answer of the name server it would.
    expect(edge.log('PUT')).toEqual([]);
    expect(sync.status().state).toBe('synced');
  });

  it('is left alone also when the old addresses come back, once the name server is known to change', async () => {
    const { edge, db, replica, sync } = await synced();
    const host = 'sip.carrier.example.com';
    const put = (address: string, password?: string) => {
      edge.dns.set(host, [address]);
      return replica.client.trunks.put('main', password ? trunk({ auth: digest(password) }) : db.trunks.get('main')!);
    };
    // Somebody else's password, and the repair meets another answer of the name server.
    await vi.advanceTimersByTimeAsync(1);
    await put('203.0.113.10', 'not ours');
    edge.dns.set(host, ['203.0.113.77']);
    await reported(sync.requestSync(), 1);
    expect(edge.trunkConfig('main')?.auth.password).toBe(trunk().auth.password);
    const before = edge.replacements;
    // Another replica pushes the right settings twice, and ends on the same addresses.
    await put('203.0.113.10');
    await vi.advanceTimersByTimeAsync(1);
    await put('203.0.113.77');
    expect(edge.replacements).toBe(before + 2);
    edge.requests.length = 0;
    await pass(3 * CHECK);
    expect(edge.log('PUT')).toEqual([]);
  });
});
