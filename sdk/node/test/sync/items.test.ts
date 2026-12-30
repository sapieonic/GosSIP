import { inspect } from 'node:util';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { DidConfig, GossipApiError, TrunkSourceData } from '../../src/index.js';
import { number, trunk } from '../support.js';
import { CHECK, gate, MINUTE, pass, reported, settle, setUp } from './support.js';

beforeEach(() => void vi.useFakeTimers());

/** Two trunks with a number each, in sync. */
async function synced(options: Parameters<typeof setUp>[0] = {}, edgeOptions: Parameters<typeof setUp>[1] = {}) {
  const context = setUp(options, edgeOptions);
  context.db.trunks.set('a', trunk({ host: 'a.example.com' })).set('b', trunk({ host: 'b.example.com' }));
  context.db.dids.set(number(1), { trunk_id: 'a' }).set(number(2), { trunk_id: 'b' });
  context.sync.start();
  await settle();
  expect(context.sync.status().state).toBe('synced');
  context.edge.requests.length = 0;
  context.replica.results.length = 0;
  return context;
}
const digest = (password: string) => ({ mode: 'digest', username: 'acct-1', password }) as const;

describe('changes in the application', () => {
  it('pushes only the edited trunk', async () => {
    const { edge, db, replica, sync } = await synced();
    db.trunks.set('a', trunk({ host: 'a.example.com', max_channels: 4 }));
    const report = await reported(sync.requestSync());
    expect(report).toMatchObject({ outcome: 'complete', pushed: 1, deleted: 0, problems: 0 });
    expect(edge.log('PUT')).toEqual(['PUT /v1/trunks/a']);
    expect(replica.outcomes).toEqual(['trunk:a synced']);
  });

  it('pushes a rotated password, which no GET would show', async () => {
    const { edge, db, sync } = await synced();
    db.trunks.set('a', trunk({ host: 'a.example.com', auth: digest('pw-two') }));
    await reported(sync.requestSync());
    expect(edge.log('PUT')).toEqual(['PUT /v1/trunks/a']);
    expect(edge.trunkConfig('a')?.auth.password).toBe('pw-two');
  });

  it('finds an edit that nobody announced with the next check', async () => {
    const { edge, db } = await synced();
    db.trunks.set('a', trunk({ host: 'a.example.com', auth: digest('pw-two') }));
    await pass(CHECK);
    expect(edge.trunkConfig('a')?.auth.password).toBe('pw-two');
  });

  it('deletes the numbers of a deleted trunk first', async () => {
    const { edge, db, replica, sync } = await synced();
    db.trunks.delete('a');
    db.dids.delete(number(1));
    const report = await reported(sync.requestSync());
    expect(report).toMatchObject({ deleted: 2, problems: 0 });
    expect(edge.log('DELETE')).toEqual([`DELETE /v1/dids/${number(1)}`, 'DELETE /v1/trunks/a']);
    expect(replica.outcomes).toEqual([`did:${number(1)} deleted`, 'trunk:a deleted']);
    expect(sync.status().state).toBe('synced');
  });

  it('a disabled trunk leaves the edge although its numbers are still in the source', async () => {
    const { edge, db, replica, sync } = await synced();
    const config = db.trunks.get('a')!;
    db.trunks.delete('a');
    await reported(sync.requestSync());
    expect(edge.trunkIds).toEqual(['b']);
    expect(edge.numbers).toEqual({ [number(2)]: 'b' });
    expect(replica.outcomes).toEqual([`did:${number(1)} rejected trunk_not_in_source`, 'trunk:a deleted']);
    expect(sync.status().state).toBe('degraded');
    db.trunks.set('a', config);
    await reported(sync.requestSync());
    expect(edge.numbers).toEqual({ [number(1)]: 'a', [number(2)]: 'b' });
    expect(sync.status().state).toBe('synced');
  });

  it('counts what there is; a deleted item is told once and then gone', async () => {
    const { db, replica, sync } = await synced();
    db.trunks.delete('b');
    db.dids.delete(number(2));
    expect(await reported(sync.requestSync())).toMatchObject({ deleted: 2 });
    expect(replica.outcomes).toEqual([`did:${number(2)} deleted`, 'trunk:b deleted']);
    expect(sync.status().counts).toEqual({ synced: 2, rejected: 0, failed: 0, blocked: 0 });
  });

  it('moves a number to a new trunk before the old one goes', async () => {
    const { edge, db, sync } = await synced();
    db.trunks.delete('a');
    db.trunks.set('c', trunk({ host: 'c.example.com' }));
    db.dids.set(number(1), { trunk_id: 'c' });
    expect((await reported(sync.requestSync())).problems).toBe(0);
    expect(edge.log().slice(3, 6)).toEqual(['PUT /v1/trunks/c', `PUT /v1/dids/${number(1)}`, 'DELETE /v1/trunks/a']);
    // Never without a trunk in between.
    expect(edge.log('DELETE')).toEqual(['DELETE /v1/trunks/a']);
  });

  it('an edit during a run is pushed by one more run, however many calls come', async () => {
    const { edge, db, sync } = await synced();
    const held = gate();
    edge.onRequest = async (r) => {
      if (r.method === 'PUT') await held.wait;
    };
    db.trunks.set('a', trunk({ host: 'a.example.com', cps: 1 }));
    const first = sync.requestSync();
    await settle();
    db.trunks.set('b', trunk({ host: 'b.example.com', cps: 2 }));
    const later = Array.from({ length: 20 }, () => sync.requestSync());
    held.open();
    await settle();
    await first;
    const reports = await Promise.all(later);
    expect(new Set(reports).size).toBe(1);
    expect(edge.trunk('b')?.cps).toBe(2);
    expect(edge.log().filter((l) => l === 'GET /v1/health')).toHaveLength(2);
  });

  it('a call before the source is read joins the run', async () => {
    const { edge, db, sync } = await synced();
    const held = gate();
    edge.onRequest = async (r) => {
      if (r.path === '/v1/health') await held.wait;
    };
    const first = sync.requestSync();
    await settle();
    db.trunks.set('a', trunk({ host: 'a.example.com', cps: 1 }));
    const second = sync.requestSync();
    held.open();
    await settle();
    expect(await second).toBe(await first);
    expect(edge.trunk('a')?.cps).toBe(1);
    expect(edge.log().filter((l) => l === 'GET /v1/health')).toHaveLength(1);
  });

  it('sees an edit made while it was pushing, even if nobody calls', async () => {
    const { edge, db, sync } = await synced();
    db.trunks.set('a', trunk({ host: 'a.example.com', cps: 1 }));
    edge.onRequest = (r) => {
      if (r.method !== 'PUT') return;
      edge.onRequest = undefined;
      db.trunks.set('b', trunk({ host: 'b.example.com', cps: 2 }));
    };
    await reported(sync.requestSync());
    expect(edge.trunk('b')?.cps).toBe(2);
  });
});

describe('changes on the edge', () => {
  it('repairs what somebody removed or changed there', async () => {
    const { edge, sync } = await synced();
    edge.removeDid(number(1));
    edge.removeTrunk('a');
    edge.setTrunk('b', trunk({ host: 'b.example.com', max_channels: 1 }));
    edge.setDid(number(2), { trunk_id: 'b', offer_url: 'https://other.example.com/offer' });
    edge.setTrunk('stranger', trunk());
    edge.setDid(number(9), { trunk_id: 'stranger' });
    await pass(CHECK);
    expect(edge.trunkIds).toEqual(['a', 'b']);
    expect(edge.trunk('b')?.max_channels).toBe(10);
    expect(edge.numbers).toEqual({ [number(1)]: 'a', [number(2)]: 'b' });
    expect(sync.status().state).toBe('synced');
  });

  it('repairs a password that somebody else set', async () => {
    const { edge } = await synced();
    edge.setTrunk('a', trunk({ host: 'a.example.com', auth: digest('typo') }));
    await pass(CHECK);
    expect(edge.trunkConfig('a')?.auth.password).toBe('pw-one-secret');
    expect(edge.log('PUT')).toEqual(['PUT /v1/trunks/a']);
  });

  it('deletes nothing unknown when told not to', async () => {
    const { edge, db, sync } = await synced({ deleteUnknown: false });
    db.trunks.delete('a');
    db.dids.delete(number(1));
    await reported(sync.requestSync());
    expect(edge.log('DELETE')).toEqual([]);
    expect(sync.status().state).toBe('synced');
  });

  it('leaves numbers alone when the source does not mention them', async () => {
    const { edge, db, replica, sync } = setUp({ source: async () => ({ trunks: db.read().trunks }) });
    edge.setTrunk('a', trunk());
    edge.setTrunk('old', trunk());
    edge.setDid(number(1), { trunk_id: 'a' });
    edge.setDid(number(2), { trunk_id: 'old' });
    db.trunks.set('a', trunk());
    sync.start();
    await settle();
    expect(edge.numbers).toEqual({ [number(1)]: 'a', [number(2)]: 'old' });
    expect(sync.status().problems).toMatchObject([{ kind: 'trunk', id: 'old', status: 'blocked', code: 'conflict' }]);
    // It is said once, not at every check.
    await pass(3 * CHECK);
    expect(replica.results.filter((r) => r.id === 'old')).toHaveLength(1);
    edge.removeDid(number(2));
    await pass(CHECK);
    expect(edge.trunkIds).toEqual(['a']);
  });

  it('treats something that is already gone as deleted', async () => {
    const { edge, db, replica, sync } = await synced();
    db.trunks.delete('a');
    db.dids.delete(number(1));
    edge.onRequest = (r) => {
      if (r.method === 'DELETE') {
        edge.removeDid(number(1));
        edge.removeTrunk('a');
      }
    };
    await reported(sync.requestSync());
    expect(replica.outcomes).toEqual([`did:${number(1)} deleted`, 'trunk:a deleted']);
  });
});

describe('DNS', () => {
  it('a check never replaces a trunk because the name server answers in another order', async () => {
    const { edge, sync } = await synced();
    edge.dns.set('a.example.com', ['203.0.113.12', '203.0.113.11']);
    await pass(12 * CHECK);
    expect(edge.log('PUT')).toEqual([]);
    expect(edge.replacements).toBe(0);
    // Only on request.
    await reported(sync.requestSync({ force: true }));
    expect(edge.log('PUT')).toHaveLength(2);
    expect(edge.trunk('a')?.resolved_addresses).toEqual(['203.0.113.12', '203.0.113.11']);
  });
});

describe('bad data', () => {
  it('one refused trunk blocks only itself and its numbers', async () => {
    const { edge, db, replica, sync } = setUp();
    db.trunks
      .set('good', trunk())
      .set('no-channels', trunk({ max_channels: 0 }))
      .set('private', trunk({ host: 'private.example.com' }))
      .set('bad id!', trunk());
    db.dids.set(number(1), { trunk_id: 'good' }).set(number(2), { trunk_id: 'private' }).set('12', { trunk_id: 'good' });
    edge.dns.set('private.example.com', ['10.0.0.1']);
    sync.start();
    await settle();
    expect(replica.outcomes).toEqual([
      `did:${number(1)} synced`,
      `did:${number(2)} blocked trunk_not_on_edge`,
      'did:12 rejected invalid_id_in_source',
      'trunk:bad id! rejected invalid_id_in_source',
      'trunk:good synced',
      'trunk:no-channels rejected invalid_request',
      'trunk:private rejected invalid_trunk_host',
    ]);
    const byId = Object.fromEntries(sync.status().problems.map((p) => [p.id, p]));
    expect(byId['no-channels']).toMatchObject({ field: 'max_channels', problem: 'minimum' });
    expect(byId['private']).toMatchObject({ problem: 'private_address' });
    expect(byId['private']).not.toHaveProperty('retryAt');
    expect(sync.status()).toMatchObject({ state: 'degraded', synced: true });
  });

  it('does not hammer a refusal, and tries at once when the data changes', async () => {
    const { edge, db, sync } = await synced();
    const puts = () => edge.log('PUT').length;
    db.trunks.set('a', trunk({ host: 'a.example.com', max_channels: 0 }));
    await reported(sync.requestSync());
    expect(puts()).toBe(1);
    for (let i = 0; i < 5; i++) await reported(sync.requestSync());
    expect(puts()).toBe(1);
    await pass(CHECK);
    expect(puts()).toBe(2);
    await reported(sync.requestSync({ retryRejected: true }));
    expect(puts()).toBe(3);
    db.trunks.set('a', trunk({ host: 'a.example.com', max_channels: 1 }));
    await reported(sync.requestSync());
    expect(puts()).toBe(4);
    expect(sync.status().state).toBe('synced');
  });

  it('keeps the old version of a trunk whose new version is refused', async () => {
    const { edge, db, sync } = await synced();
    db.trunks.set('a', trunk({ host: 'a.example.com', max_channels: 0 }));
    db.dids.set(number(3), { trunk_id: 'a' });
    await reported(sync.requestSync());
    expect(edge.trunk('a')?.max_channels).toBe(10);
    // It is there, so its numbers work.
    expect(edge.numbers[number(3)]).toBe('a');
  });

  it('a host that does not resolve right now is tried again soon, with growing waits', async () => {
    const { edge, db, replica, sync } = await synced();
    edge.dns.set('new.example.com', null);
    db.trunks.set('new', trunk({ host: 'new.example.com' }));
    db.dids.set(number(3), { trunk_id: 'new' });
    await reported(sync.requestSync());
    expect(replica.outcomes).toContain('trunk:new failed invalid_trunk_host');
    const [problem] = sync.status().problems.filter((p) => p.kind === 'trunk');
    expect(problem?.retryAt!.getTime()).toBeLessThanOrEqual(Date.now() + 2_000);
    await pass(4 * MINUTE);
    const tries = edge.log('PUT').filter((l) => l.endsWith('/new')).length;
    expect(tries).toBeGreaterThanOrEqual(6);
    expect(tries).toBeLessThanOrEqual(14);
    edge.dns.delete('new.example.com');
    await pass(MINUTE);
    expect(edge.numbers[number(3)]).toBe('new');
    expect(sync.status().state).toBe('synced');
  });

  it('a number of another consumer is reported and does not stop the rest', async () => {
    const { edge, db, replica, sync } = await synced();
    edge.setForeignNumber(number(3));
    db.dids.set(number(3), { trunk_id: 'a' }).set(number(4), { trunk_id: 'a' });
    await reported(sync.requestSync());
    expect(replica.outcomes).toEqual([
      `did:${number(3)} rejected did_owned_by_other_consumer`,
      `did:${number(4)} synced`,
    ]);
    edge.setForeignNumber(number(3), false);
    await pass(CHECK);
    expect(edge.numbers[number(3)]).toBe('a');
  });

  it('makes room when the limit is full with trunks that are to go', async () => {
    const { edge, db, sync } = await synced({}, { maxTrunks: 2, maxDids: 2 });
    db.trunks.delete('a');
    db.dids.delete(number(1));
    db.trunks.set('c', trunk({ host: 'c.example.com' }));
    db.dids.set(number(3), { trunk_id: 'c' });
    expect((await reported(sync.requestSync())).problems).toBe(0);
    expect(edge.trunkIds).toEqual(['b', 'c']);
    expect(edge.numbers).toEqual({ [number(2)]: 'b', [number(3)]: 'c' });
  });

  it('reports a limit that is really full, and uses room that appears later', async () => {
    const { edge, db, sync } = await synced({}, { maxTrunks: 2 });
    db.trunks.set('c', trunk({ host: 'c.example.com' }));
    await reported(sync.requestSync());
    expect(sync.status().problems).toMatchObject([{ id: 'c', status: 'rejected', problem: 'limit_reached' }]);
    db.trunks.delete('a');
    db.dids.delete(number(1));
    await reported(sync.requestSync());
    expect(edge.trunkIds).toEqual(['b', 'c']);
    expect(sync.status().state).toBe('synced');
  });
});

describe('the source', () => {
  it.each([
    ['throws', () => Promise.reject(new Error('postgres://user:secret@db'))],
    ['throws at once', () => { throw new Error('postgres://user:secret@db'); }],
    ['returns nothing', async () => undefined as unknown as TrunkSourceData],
    ['returns something else', async () => ({ trunks: {} }) as unknown as TrunkSourceData],
  ])('%s: nothing changes, and it is asked again', async (_name, broken) => {
    let working = true;
    const { edge, db, replica, sync } = setUp({ source: async () => (working ? db.read() : broken()) });
    db.trunks.set('a', trunk());
    sync.start();
    await settle();
    working = false;
    const before = edge.requests.length;
    expect((await reported(sync.requestSync())).outcome).toBe('source_error');
    await pass(MINUTE);
    expect(edge.requests.slice(before).every((r) => r.method === 'GET')).toBe(true);
    expect(edge.trunkIds).toEqual(['a']);
    expect(sync.status().state).toBe('failing');
    expect(replica.errors.every((e) => e.phase === 'source')).toBe(true);
    // The application's error can hold anything, so it goes to the hook and not into the log.
    expect(inspect(replica.logger.lines, { depth: 5 })).not.toContain('secret');
    working = true;
    db.trunks.set('b', trunk());
    await pass(30_000);
    expect(edge.trunkIds).toEqual(['a', 'b']);
  });

  it('that hangs is given up, and its signal says so', async () => {
    let aborted = false;
    const source = ({ signal }: { signal: AbortSignal }) =>
      new Promise<never>(() => signal.addEventListener('abort', () => (aborted = true)));
    const { replica, sync } = setUp({ source, sourceTimeoutMs: 5_000 });
    sync.start();
    await pass(5_000);
    expect(replica.errors).toMatchObject([{ phase: 'source' }]);
    expect(aborted).toBe(true);
  });

  it('that is suddenly empty deletes nothing and says so once', async () => {
    const { edge, db, replica, sync } = await synced();
    db.trunks.clear();
    db.dids.clear();
    await reported(sync.requestSync());
    await pass(3 * CHECK);
    expect(edge.log('DELETE')).toEqual([]);
    expect(replica.errors.map((e) => e.phase)).toEqual(['empty_source']);
    expect(sync.status()).toMatchObject({ state: 'degraded', emptySource: true });
    db.trunks.set('a', trunk({ host: 'a.example.com' }));
    db.dids.set(number(1), { trunk_id: 'a' });
    await reported(sync.requestSync());
    expect(sync.status()).toMatchObject({ state: 'synced', emptySource: false });
    expect(edge.trunkIds).toEqual(['a']);
  });

  it('that is empty on purpose deletes with allowEmpty', async () => {
    const { edge, db, sync } = await synced({ allowEmpty: true });
    db.trunks.clear();
    db.dids.clear();
    await reported(sync.requestSync());
    expect(edge.trunkIds).toEqual([]);
    expect(sync.status().state).toBe('synced');
  });

  it('that is empty on an empty edge is fine', async () => {
    const { replica, sync } = setUp();
    sync.start();
    await settle();
    expect(sync.status().state).toBe('synced');
    expect(replica.errors).toEqual([]);
  });

  it('without any numbers, while the edge has some, deletes none and says so once', async () => {
    const { edge, db, replica, sync } = setUp();
    db.trunks.set('a', trunk()).set('b', trunk());
    db.dids.set(number(1), { trunk_id: 'a' }).set(number(2), { trunk_id: 'b' });
    sync.start();
    await settle();
    db.dids.clear();
    await pass(3 * CHECK);
    expect(Object.keys(edge.numbers)).toHaveLength(2);
    expect(replica.errors).toMatchObject([{ phase: 'empty_source' }]);
    expect(sync.status()).toMatchObject({ state: 'degraded', emptySource: true });

    // Edits of trunks still arrive, and a trunk that goes takes its numbers along.
    db.trunks.delete('b');
    db.trunks.set('a', trunk({ cps: 1 }));
    await reported(sync.requestSync());
    expect(edge.trunkIds).toEqual(['a']);
    expect(edge.trunk('a')?.cps).toBe(1);
    expect(edge.numbers).toEqual({ [number(1)]: 'a' });

    // On purpose: delete the last number by hand.
    await replica.client.dids.delete(number(1));
    await reported(sync.requestSync());
    expect(sync.status()).toMatchObject({ state: 'synced', emptySource: false });
  });

  it('without any numbers deletes them all with allowEmpty', async () => {
    const { edge, db, sync } = setUp({ allowEmpty: true });
    db.trunks.set('a', trunk());
    db.dids.set(number(1), { trunk_id: 'a' });
    sync.start();
    await settle();
    db.dids.clear();
    await reported(sync.requestSync());
    expect(edge.numbers).toEqual({});
    expect(edge.trunkIds).toEqual(['a']);
  });

  it('with an item that cannot be written as JSON reports that one and leaves it as it is', async () => {
    const { edge, db, replica, sync } = setUp({
      source: async () => {
        const data = db.read();
        if (broken) {
          for (const t of data.trunks) if (t.id === 'b') t.config.cps = 5n as unknown as number;
          const loop: Record<string, unknown> = { trunk_id: 'a' };
          loop['self'] = loop;
          data.dids[0]!.config = loop as unknown as DidConfig;
        }
        return data;
      },
    });
    let broken = false;
    db.trunks.set('a', trunk()).set('b', trunk());
    db.dids.set(number(1), { trunk_id: 'a' });
    sync.start();
    await settle();
    broken = true;
    db.trunks.set('a', trunk({ cps: 1 })).set('c', trunk());
    expect(await reported(sync.requestSync())).toMatchObject({ outcome: 'complete', problems: 2 });
    expect(edge.trunkIds).toEqual(['a', 'b', 'c']);
    expect(edge.trunk('a')?.cps).toBe(1);
    expect(edge.numbers).toEqual({ [number(1)]: 'a' });
    expect(sync.status().problems.map((p) => [p.id, p.status, p.code]).sort()).toEqual([
      [number(1), 'rejected', 'not_serialisable'],
      ['b', 'rejected', 'not_serialisable'],
    ]);
    expect(replica.errors.map((e) => e.phase)).toEqual(['invalid_source']);
  });

  it('with the same id twice leaves that item alone', async () => {
    let double = false;
    const { edge, db, replica, sync } = setUp({
      source: async () => {
        const data = db.read();
        if (double) data.trunks.push({ id: 'a', config: trunk({ cps: 1 }) });
        return data;
      },
    });
    db.trunks.set('a', trunk()).set('b', trunk());
    db.dids.set(number(1), { trunk_id: 'a' });
    sync.start();
    await settle();
    double = true;
    db.trunks.set('b', trunk({ cps: 2 }));
    await reported(sync.requestSync());
    expect(replica.outcomes).toContain('trunk:a rejected duplicate_in_source');
    expect(edge.trunk('a')?.cps).toBe(5);
    expect(edge.trunk('b')?.cps).toBe(2);
    expect(edge.numbers).toEqual({ [number(1)]: 'a' });
  });

  it('with an entry without an id deletes nothing, since it could be anyone', async () => {
    const extra: object[] = [];
    const { edge, db, sync } = setUp({
      source: async () => {
        const data = db.read();
        return { ...data, trunks: [...data.trunks, ...extra] } as TrunkSourceData;
      },
    });
    db.trunks.set('a', trunk()).set('b', trunk());
    sync.start();
    await settle();
    db.trunks.delete('a');
    extra.push({ config: trunk() });
    await reported(sync.requestSync());
    expect(edge.trunkIds).toEqual(['a', 'b']);
    expect(edge.log('DELETE')).toEqual([]);
    expect(sync.status().state).toBe('degraded');
  });

  it('that never gives the same answer twice does not spin for ever', async () => {
    let n = 0;
    const { edge, sync } = setUp({
      source: async () => ({ trunks: [{ id: 'a', config: trunk({ cps: (++n % 50) + 1 }) }] }),
    });
    sync.start();
    await settle();
    expect(sync.status()).toMatchObject({ state: 'failing', lastOutcome: 'source_error' });
    expect(edge.log('PUT').length).toBeLessThanOrEqual(5);
  });
});

describe('answers of the control API', () => {
  it('401: loud, slow, and no other request', async () => {
    const { edge, db, replica, sync } = await synced();
    edge.fail({ kind: 'answer', status: 401, code: 'unauthorized', times: Infinity });
    db.trunks.set('a', trunk({ host: 'a.example.com', cps: 1 }));
    expect((await reported(sync.requestSync())).outcome).toBe('unauthorized');
    expect(replica.errors).toMatchObject([{ phase: 'auth' }]);
    expect(replica.logger.lines.some((l) => l.level === 'error' && /token/.test(l.message))).toBe(true);
    const before = edge.requests.length;
    await pass(4 * MINUTE);
    expect(edge.requests.length - before).toBeGreaterThanOrEqual(3);
    expect(edge.requests.length - before).toBeLessThanOrEqual(9);
    edge.clearFaults();
    await pass(MINUTE);
    expect(edge.trunk('a')?.cps).toBe(1);
  });

  it('a 401 in the middle of a run ends it', async () => {
    const { edge, db, sync } = await synced({ concurrency: 1 });
    for (let i = 0; i < 10; i++) db.trunks.set(`t${i}`, trunk());
    edge.fail({ method: 'PUT', kind: 'answer', status: 401, code: 'unauthorized', times: Infinity });
    expect((await reported(sync.requestSync())).outcome).toBe('unauthorized');
    expect(edge.log('PUT')).toHaveLength(1);
  });

  it.each([undefined, 'PUT'] as const)('429 for failed logins is about the token, not about the pace (%s)', async (method) => {
    const { edge, db, replica, sync } = await synced({ concurrency: 1 });
    db.trunks.set('a', trunk({ host: 'a.example.com', cps: 1 })).set('b', trunk({ host: 'b.example.com', cps: 1 }));
    const details = { reason: 'auth_failures' };
    edge.fail({ ...(method ? { method } : {}), kind: 'answer', status: 429, code: 'rate_limited', retryAfterS: 3, details, times: Infinity });
    expect((await reported(sync.requestSync())).outcome).toBe('unauthorized');
    expect(replica.errors).toMatchObject([{ phase: 'auth' }]);
    const before = edge.requests.length;
    await pass(25_000);
    expect(edge.requests.length).toBe(before);
  });

  it('429: waits as long as asked, then goes on', async () => {
    const { edge, db, sync } = await synced({ concurrency: 1 });
    for (let i = 0; i < 5; i++) db.trunks.set(`t${i}`, trunk());
    edge.fail({ method: 'PUT', kind: 'answer', status: 429, code: 'rate_limited', retryAfterS: 20 });
    expect((await reported(sync.requestSync())).outcome).toBe('edge_error');
    expect(edge.log('PUT')).toHaveLength(1);
    await pass(19_900);
    expect(edge.log('PUT')).toHaveLength(1);
    await pass(1_200);
    expect(edge.trunkIds).toHaveLength(7);
    expect(sync.status().state).toBe('synced');
  });

  it('5xx for one item: the others go on, it is tried again soon', async () => {
    const { edge, db, replica, sync } = await synced();
    db.trunks.set('a', trunk({ host: 'a.example.com', cps: 1 })).set('b', trunk({ host: 'b.example.com', cps: 2 }));
    edge.fail({ path: /trunks\/a$/, kind: 'answer', status: 500, code: 'internal_error' });
    await reported(sync.requestSync());
    expect(replica.outcomes).toEqual(['trunk:a failed internal_error', 'trunk:b synced']);
    await pass(2_000);
    expect(edge.trunk('a')?.cps).toBe(1);
    expect(sync.status().state).toBe('synced');
  });

  it.each(['lose_response', 'hang'] as const)('%s on a PUT: pushed again, replaced at most once', async (kind) => {
    const { edge, db, sync } = await synced();
    db.trunks.set('a', trunk({ host: 'a.example.com', auth: digest('pw-two') }));
    edge.fail({ method: 'PUT', kind });
    void sync.requestSync();
    await pass(15_000);
    expect(edge.trunkConfig('a')?.auth.password).toBe('pw-two');
    expect(edge.replacements).toBe(1);
    expect(sync.status().state).toBe('synced');
  });

  it('a body that makes no sense fails the run or the item, never more', async () => {
    const { edge, db, sync } = await synced();
    edge.fail({ path: /health/, kind: 'answer', status: 200, body: '<html>' });
    expect((await reported(sync.requestSync())).outcome).toBe('edge_error');
    edge.fail({ path: /trunks$/, kind: 'answer', status: 200, body: '{"items":[{}],"next_cursor":null}' });
    expect((await reported(sync.requestSync())).outcome).toBe('edge_error');
    db.trunks.set('a', trunk({ host: 'a.example.com', cps: 1 }));
    edge.fail({ method: 'PUT', kind: 'answer', status: 200, body: '{}' });
    expect((await reported(sync.requestSync())).problems).toBe(1);
    await pass(2_000);
    expect(edge.trunk('a')?.cps).toBe(1);
    expect(edge.log('DELETE')).toEqual([]);
  });

  it('404 from a wrong address changes nothing', async () => {
    const { edge, sync } = await synced();
    edge.fail({ kind: 'answer', status: 404, code: 'not_found', details: { resource: 'route' }, times: Infinity });
    expect((await reported(sync.requestSync())).outcome).toBe('edge_error');
    expect(edge.requests.every((r) => r.method === 'GET')).toBe(true);
  });

  it('a deletion that fails is tried again, for numbers and for trunks', async () => {
    const { edge, db, sync } = await synced();
    db.trunks.delete('a');
    db.dids.delete(number(1));
    edge.fail({ method: 'DELETE', kind: 'answer', status: 500, code: 'internal_error', times: 2 });
    await reported(sync.requestSync());
    expect(edge.trunkIds).toEqual(['a', 'b']);
    expect(sync.status().state).toBe('degraded');
    await pass(20_000); // long before the next check
    expect(edge.log('DELETE')).toHaveLength(4);
    expect(edge.trunkIds).toEqual(['b']);
    expect(edge.numbers).toEqual({ [number(2)]: 'b' });
    expect(sync.status().state).toBe('synced');
  });

  it('409 while a number still uses the trunk: tried again', async () => {
    const { edge, db, sync } = await synced();
    db.trunks.delete('a');
    db.dids.delete(number(1));
    // Somebody adds a number after the list was read.
    edge.onRequest = (r) => {
      if (r.method === 'DELETE' && r.path.endsWith('/a')) edge.setDid(number(7), { trunk_id: 'a' });
    };
    await reported(sync.requestSync());
    expect(sync.status().problems).toMatchObject([{ id: 'a', status: 'failed', code: 'conflict' }]);
    edge.onRequest = undefined;
    await pass(2_000);
    expect(edge.trunkIds).toEqual(['b']);
  });
});

it('never has more requests open than allowed', async () => {
  const { edge, db, sync } = setUp({ concurrency: 3 });
  for (let i = 0; i < 40; i++) {
    db.trunks.set(`t${i}`, trunk());
    db.dids.set(number(i), { trunk_id: `t${i}` });
  }
  let open = 0;
  let most = 0;
  edge.onRequest = async () => {
    most = Math.max(most, ++open);
    await new Promise((resolve) => setTimeout(resolve, 1));
    open--;
  };
  sync.start();
  await pass(1_000);
  expect(most).toBe(3);
  expect(sync.status().counts.synced).toBe(80);
});

it('hooks and loggers that throw or reject do not disturb it', async () => {
  const boom = vi.fn(() => {
    throw new Error('boom');
  });
  const reject = vi.fn(() => Promise.reject(new Error('boom')));
  const { edge, db, sync } = setUp({
    onResult: boom,
    onHealth: reject,
    onError: boom,
    onBootChange: reject as unknown as () => void,
    logger: { debug: boom, info: boom, warn: boom, error: boom },
  });
  db.trunks.set('a', trunk()).set('bad', trunk({ max_channels: 0 }));
  sync.start();
  await settle();
  edge.restart();
  edge.fail({ kind: 'refuse' });
  sync.handleCallback(edge.edgeStarted());
  await pass(MINUTE);
  expect(edge.trunkIds).toEqual(['a']);
  expect(sync.status().state).toBe('degraded');
  expect(boom).toHaveBeenCalled();
  expect(reject).toHaveBeenCalled();
});

it('shows no password, token or full number where it could be logged', async () => {
  const { edge, db, replica, sync } = await synced();
  edge.setForeignNumber(number(3));
  db.trunks.set('a', trunk({ max_channels: 0 }));
  db.dids.set(number(3), { trunk_id: 'b', offer_url: 'https://voice.example.com/offer?key=stream-secret' });
  await reported(sync.requestSync());
  edge.fail({ kind: 'answer', status: 401, code: 'unauthorized' });
  await reported(sync.requestSync());
  const shown = [
    inspect(sync, { depth: 10, showHidden: true }),
    JSON.stringify(sync),
    inspect(replica.logger.lines, { depth: 10 }),
    ...replica.errors.map((e) => inspect(e.error as GossipApiError)),
  ].join('\n');
  expect(replica.logger.lines.length).toBeGreaterThan(5);
  for (const secret of ['pw-one-secret', edge.token, 'stream-secret', number(1), number(3)]) {
    expect(shown).not.toContain(secret);
  }
  // Results carry the number, because the application needs it; the documentation says so.
  expect(JSON.stringify(sync.status())).not.toContain('pw-one-secret');
});
