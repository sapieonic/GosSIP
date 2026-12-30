import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { TrunkConfig, TrunkSourceData } from '../../src/index.js';
import { number, trunk } from '../support.js';
import { CHECK, pass, Replica, reported, settle, setUp } from './support.js';

// The function that turns the application's rows into trunks and numbers has a bug. A bug must not
// read as "delete this": the numbers are live, and nobody asked for them to go.

beforeEach(() => void vi.useFakeTimers());

type Entry = Record<string, unknown>;

/** Two trunks, three numbers, in sync; `spoil` then changes what the source returns. */
async function synced() {
  let spoil: ((data: { trunks: Entry[]; dids: Entry[] }) => void) | undefined;
  const context = setUp({
    source: async () => {
      const data = context.db.read();
      spoil?.(data as unknown as { trunks: Entry[]; dids: Entry[] });
      return data as TrunkSourceData;
    },
  });
  const { db, edge, replica, sync } = context;
  db.trunks.set('a', trunk({ host: 'a.example.com' })).set('b', trunk({ host: 'b.example.com' }));
  db.dids.set(number(1), { trunk_id: 'a' }).set(number(2), { trunk_id: 'a' }).set(number(3), { trunk_id: 'b' });
  sync.start();
  await settle();
  expect(sync.status().state).toBe('synced');
  edge.requests.length = 0;
  replica.results.length = 0;
  return { ...context, spoil: (change: typeof spoil) => void (spoil = change) };
}

describe('a mapping bug deletes nothing', () => {
  it.each<[string, string, (data: { trunks: Entry[]; dids: Entry[] }) => void]>([
    ['a number without its +', 'invalid_id_in_source', ({ dids }) => dids.forEach((d) => (d['number'] = String(d['number']).slice(1)))],
    ['one number without its +', 'invalid_id_in_source', ({ dids }) => void (dids[0]!['number'] = '918055500001')],
    ['a number that is a number', 'invalid_id_in_source', ({ dids }) => void (dids[0]!['number'] = 918055500001)],
    ['a number under another name', 'no_id_in_source', ({ dids }) => dids.forEach((d) => delete d['number'])],
    ['an entry that is null', 'no_id_in_source', ({ dids }) => void dids.splice(0, 1, null as unknown as Entry)],
    ['a number without config', 'no_config_in_source', ({ dids }) => dids.forEach((d) => delete d['config'])],
    ['a config that is a string', 'no_config_in_source', ({ dids }) => dids.forEach((d) => (d['config'] = '{}'))],
    ['trunk_id undefined', 'invalid_trunk_id_in_source', ({ dids }) => dids.forEach((d) => (d['config'] = {}))],
    ['trunk_id null', 'invalid_trunk_id_in_source', ({ dids }) => dids.forEach((d) => (d['config'] = { trunk_id: null }))],
    ['trunk_id a number', 'invalid_trunk_id_in_source', ({ dids }) => dids.forEach((d) => (d['config'] = { trunk_id: 7 }))],
    ['a trunk without config', 'no_config_in_source', ({ trunks }) => trunks.forEach((t) => delete t['config'])],
    ['a trunk id that is a number', 'invalid_id_in_source', ({ trunks }) => void (trunks[0]!['id'] = 7)],
    [
      'ids the edge does not take, on both sides',
      'invalid_id_in_source',
      ({ trunks, dids }) => {
        for (const t of trunks) t['id'] = `org/${String(t['id'])}`;
        for (const d of dids) d['config'] = { trunk_id: `org/${(d['config'] as { trunk_id: string }).trunk_id}` };
      },
    ],
  ])('%s', async (_name, problem, change) => {
    const { edge, replica, spoil, sync } = await synced();
    spoil(change);
    const report = await reported(sync.requestSync());
    await pass(2 * CHECK);
    expect(edge.log().filter((line) => !line.startsWith('GET'))).toEqual([]);
    expect(edge.trunkIds).toEqual(['a', 'b']);
    expect(edge.numbers).toEqual({ [number(1)]: 'a', [number(2)]: 'a', [number(3)]: 'b' });

    expect(report.problems).toBeGreaterThan(0);
    expect(sync.status().state).toBe('degraded');
    expect(sync.status().problems.map((p) => p.code)).toContain(problem);
    // Told once, not at every check.
    expect(replica.errors.map((e) => e.phase)).toEqual(['invalid_source']);
    expect(String(replica.errors[0]?.error)).toContain(problem);
    // Neither here nor in the log is there a full number.
    expect(JSON.stringify([String(replica.errors[0]?.error), replica.logger.lines])).not.toMatch(/9180555000/);

    spoil(undefined);
    await reported(sync.requestSync());
    expect(sync.status().state).toBe('synced');
    spoil(change);
    await reported(sync.requestSync());
    expect(replica.errors).toHaveLength(2);
  });

  it('what is not in doubt still changes: other edits, and numbers of a kind that is fine', async () => {
    const { db, edge, spoil, sync } = await synced();
    db.trunks.set('b', trunk({ host: 'b.example.com', cps: 1 })).set('c', trunk());
    db.dids.set(number(4), { trunk_id: 'c' }).delete(number(3));
    spoil(({ dids }) => void (dids[0]!['number'] = undefined));
    await reported(sync.requestSync());
    expect(edge.trunk('b')?.cps).toBe(1);
    // Number 1 is the entry without a number, and number 3 could be it: both stay.
    expect(edge.numbers).toEqual({ [number(1)]: 'a', [number(2)]: 'a', [number(3)]: 'b', [number(4)]: 'c' });
  });

  it('an entry with a good id protects only its own item', async () => {
    const { db, edge, spoil, sync } = await synced();
    db.dids.delete(number(2));
    spoil(({ dids }) => void (dids[0]!['config'] = {}));
    await reported(sync.requestSync());
    expect(edge.numbers).toEqual({ [number(1)]: 'a', [number(3)]: 'b' });
  });

  it.each<[string, (data: { trunks: Entry[]; dids: Entry[] }) => void]>([
    ['another number without its +', ({ dids }) => void (dids[0]!['number'] = '918055500001')],
    ['no usable number at all', ({ dids }) => dids.forEach((d) => delete d['number'])],
    ['an unusable row about its own number', ({ dids }) => dids.push({ number: number(3), config: {} })],
  ])('a trunk that was switched off goes, with its numbers, in spite of %s', async (_name, change) => {
    const { db, edge, spoil, sync } = await synced();
    db.trunks.delete('b');
    db.dids.delete(number(3));
    spoil(change);
    await reported(sync.requestSync());
    expect(edge.trunkIds).toEqual(['a']);
    // The numbers of the other trunk are in doubt, so they stay.
    expect(edge.numbers).toEqual({ [number(1)]: 'a', [number(2)]: 'a' });
    expect(sync.status().state).toBe('degraded');
  });

  it('goes too when a good number still points to it while another number is unusable', async () => {
    const { db, edge, spoil, sync } = await synced();
    db.trunks.delete('b');
    spoil(({ dids }) => void (dids[0]!['number'] = '918055500001'));
    await reported(sync.requestSync());
    expect(edge.trunkIds).toEqual(['a']);
    expect(edge.numbers).toEqual({ [number(1)]: 'a', [number(2)]: 'a' });
  });

  it('but stays, with its numbers, when a trunk row has no usable id: that row could be it', async () => {
    const { db, edge, spoil, sync } = await synced();
    db.trunks.delete('b');
    spoil(({ trunks }) => void trunks.push({ id: 'org/b', config: trunk() }));
    await reported(sync.requestSync());
    expect(edge.log('DELETE')).toEqual([]);
    expect(edge.trunkIds).toEqual(['a', 'b']);
  });

  it('what only a guard keeps on the edge is not called synced', async () => {
    const { db, spoil, sync } = await synced();
    expect(sync.status().counts).toMatchObject({ synced: 5 });
    db.dids.delete(number(2));
    spoil(({ trunks }) => void trunks.push({ id: 'bad id', config: trunk() }));
    await reported(sync.requestSync());
    expect(sync.status().counts).toMatchObject({ synced: 4, rejected: 1 });
  });

  it('bad rows in another order are the same rows: no new error, no second pass', async () => {
    let reads = 0;
    const bad = [{ id: 'x' }, { id: 'y' }, {}, { id: 'z z' }, { id: null }, { id: 'x' }];
    const source = async () => {
      const rows = reads++ % 2 ? bad : [...bad].reverse();
      return { trunks: [{ id: 'a', config: trunk() }, ...rows] as unknown as { id: string; config: TrunkConfig }[] };
    };
    const { replica, sync } = setUp({ source });
    sync.start();
    await settle();
    expect(reads).toBe(2);
    await pass(4 * CHECK);
    expect(replica.errors.map((e) => e.phase)).toEqual(['invalid_source']);
    expect(sync.status().problems.map((p) => p.id)).toEqual(['(no id 1)', '(no id 2)', 'x', 'y', 'z z']);
  });
});

describe('lists whose order means nothing', () => {
  const config = (lists: Partial<TrunkConfig>) => trunk({ allowed_prefixes: ['+91', '+1'], ...lists });

  it.each<[string, Partial<TrunkConfig>, Partial<TrunkConfig>]>([
    ['allowed_prefixes', { allowed_prefixes: ['+91', '+44', '+1'] }, { allowed_prefixes: ['+1', '+91', '+44', '+91'] }],
    ['allowed_caller_ids', { allowed_caller_ids: ['+9180', '+9122'] }, { allowed_caller_ids: ['+9122', '+9180'] }],
    [
      'inbound_source_cidrs',
      { inbound_source_cidrs: ['203.0.113.8/32', '198.51.100.0/24'] },
      { inbound_source_cidrs: ['198.51.100.0/24', '203.0.113.8/32'] },
    ],
    ['an empty list and none', { allowed_caller_ids: [] }, {}],
  ])('%s: another order replaces nothing', async (_name, one, other) => {
    const { edge, db, sync } = setUp();
    db.trunks.set('a', config(one));
    sync.start();
    await settle();
    for (let i = 0; i < 6; i++) {
      db.trunks.set('a', config(i % 2 ? one : other));
      await reported(sync.requestSync());
    }
    expect(edge.log('PUT')).toHaveLength(1);
    expect(edge.replacements).toBe(0);
  });

  it('two replicas that read them in different orders do not replace the trunk of each other', async () => {
    const { edge, db, sync } = setUp();
    db.trunks.set('a', config({ allowed_prefixes: ['+91', '+44'] }));
    sync.start();
    await settle();
    const second = new Replica(edge, db, {
      source: async () => ({ trunks: [{ id: 'a', config: config({ allowed_prefixes: ['+44', '+91'] }) }] }),
    });
    second.sync.start();
    await pass(3 * CHECK);
    expect(edge.replacements).toBe(0);
  });

  it('the order of codecs is a preference and is pushed', async () => {
    const { edge, db, sync } = setUp();
    db.trunks.set('a', trunk({ codecs: ['pcma', 'pcmu'] }));
    sync.start();
    await settle();
    db.trunks.set('a', trunk({ codecs: ['pcmu', 'pcma'] }));
    await reported(sync.requestSync());
    expect(edge.trunk('a')?.codecs).toEqual(['pcmu', 'pcma']);
  });

  it('does not change what the source returned', async () => {
    const mine = config({ allowed_prefixes: ['+91', '+1'] });
    const { sync } = setUp({ source: async () => ({ trunks: [{ id: 'a', config: mine }] }) });
    sync.start();
    await settle();
    expect(mine.allowed_prefixes).toEqual(['+91', '+1']);
  });
});
