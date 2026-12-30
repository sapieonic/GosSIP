/** The control API, the callbacks and TrunkSync against the real edge and the simulated trunk. */
import { afterAll, beforeAll, describe, expect, it, vi } from 'vitest';
import { createVoiceService } from '../../examples/voice-service.js';
import {
  type GossipCallback,
  GossipClient,
  type HangupCallback,
  type InboundStatusCallback,
  type MediaCall,
  MemoryEventStore,
  MemoryNonceStore,
  streamAnswer,
  type TrunkConfig,
  TrunkSync,
} from '../../src/index.js';
import { freePort, recordingLogger } from '../support.js';
import { CONSUMER, FROM, PLAN, RealEdge, SECRET, SimTrunk, TOKEN, until } from './harness.js';

const DID = '+918000000001';
const DID_2 = '+918000000002';

let edge: RealEdge;
let trunk: SimTrunk;
let publicUrl = '';
let port = 0;
/** A client of the test's own, to see what the edge has. */
let look: GossipClient;

beforeAll(async () => {
  port = await freePort();
  publicUrl = `http://127.0.0.1:${port}`;
  edge = await RealEdge.prepare(`127.0.0.1:${port}`, '15100-15199');
  trunk = await SimTrunk.start(edge.sip);
  look = new GossipClient({ baseUrl: edge.control, token: TOKEN });
});
afterAll(async () => {
  await edge?.dispose();
  await trunk?.stop();
});

const onEdge = async () => ({
  trunks: (await look.trunks.listAll()).map((t) => t.id),
  numbers: Object.fromEntries((await look.dids.listAll()).map((d) => [d.number, d.trunk_id])),
});

describe('a voice service', () => {
  const events: GossipCallback[] = [];
  const restarts: string[] = [];
  const calls = new Map<string, MediaCall>();
  const verifiedUrls: string[] = [];
  const logger = recordingLogger();
  let service: ReturnType<typeof createVoiceService>;
  const eventsOf = (id: string) => events.filter((e) => 'call_id' in e && e.call_id === id);
  const names = (id: string) => eventsOf(id).map((e) => e.event);

  beforeAll(async () => {
    const nonces = new MemoryNonceStore();
    service = createVoiceService({
      edgeUrl: edge.control,
      token: TOKEN,
      consumer: CONSUMER,
      secrets: ['gsk_the_next_secret_0123456789abcdefghijklmnop', SECRET],
      publicUrl,
      // Only a request with a good signature gets as far as the nonce store.
      nonces: { add: (key, ttl) => (verifiedUrls.push(key), nonces.add(key, ttl)) },
      events: new MemoryEventStore(),
      loadTrunks: async () => ({
        trunks: [{ id: 'sim', config: trunk.config() }],
        dids: [{ number: DID, config: { trunk_id: 'sim' } }],
      }),
      onEvent: async (event) => void events.push(event),
      onOffer: async () => streamAnswer({ stream_url: `${publicUrl.replace('http', 'ws')}/media?kind=inbound`, client_ref: 'in-1' }),
      onEdgeRestart: (old) => void restarts.push(old),
      logger,
    });
    service.media.on('call', (call) => void calls.set(call.callId, call));
    await new Promise<void>((resolve) => service.server.listen(port, '127.0.0.1', resolve));
  });
  afterAll(() => service.stop());

  it('starts before the edge and pushes when the edge is up', async () => {
    service.start();
    await until(() => service.sync.status().lastOutcome === 'unreachable');
    await edge.start();
    await until(() => service.sync.status().state === 'synced');
    expect(await onEdge()).toEqual({ trunks: ['sim'], numbers: { [DID]: 'sim' } });
    expect(restarts).toEqual([]);
  });

  it('dials, and gets signed callbacks and a signed media socket', async () => {
    const before = verifiedUrls.length;
    const { call, replayed } = await service.dial('attempt-1', PLAN.echo, FROM, 'sim');
    expect(call.client_ref).toBe('attempt-1');
    expect(replayed).toBe(false);
    const again = await service.dial('attempt-1', PLAN.echo, FROM, 'sim');
    expect(again).toMatchObject({ replayed: true, call: { id: call.id } });
    const audio = await until(() => calls.get(call.id));
    expect((await audio.playClip(Buffer.alloc(1_600, 0x55)).done).outcome).toBe('played');
    expect((await service.gossip.calls.get(call.id)).state).toBe('answered');
    expect(await service.gossip.calls.hangup(call.id)).toEqual({ ended: false });
    const hangup = (await until(() => eventsOf(call.id).find((e) => e.event === 'hangup'))) as HangupCallback;
    expect(hangup).toMatchObject({ status: 'completed', ended_by: 'local', client_ref: 'attempt-1' });
    expect(names(call.id)).toEqual(['ringing', 'answer', 'hangup']);
    expect(await service.gossip.calls.hangup(call.id)).toEqual({ ended: true });
    // Three callbacks and the upgrade of the socket.
    expect(verifiedUrls.length - before).toBe(4);
    expect(logger.lines.filter((l) => /refused/.test(l.message))).toEqual([]);
  });

  it('asks the same edge process what became of a dial', async () => {
    const request = { to: PLAN.busy, from: FROM, trunk_id: 'sim', stream_url: `${publicUrl.replace('http', 'ws')}/media` };
    const first = await service.gossip.calls.create(request, { idempotencyKey: 'attempt-1b' });
    const again = { idempotencyKey: 'attempt-1b', expectedBootId: first.bootId! };
    // From another process, which has not seen this edge.
    const other = new GossipClient({ baseUrl: edge.control, token: TOKEN });
    expect(await other.calls.create(request, again)).toMatchObject({ replayed: true, call: { id: first.call.id } });
    // Another body, and another token: refusals that say nothing about the call.
    await expect(other.calls.create({ ...request, client_ref: 'x' }, again)).rejects.toMatchObject({
      code: 'unanswered',
      reason: 'idempotency_conflict',
      bootIdBeforeDial: first.bootId,
    });
    const stranger = new GossipClient({ baseUrl: edge.control, token: 'not-the-token' });
    await expect(stranger.calls.create(request, again)).rejects.toMatchObject({ code: 'unanswered', reason: 'unauthorized' });
    // Never dialled, and refused after the key lookup: there is no call.
    const unknownTrunk = { ...again, idempotencyKey: 'attempt-1c' };
    await expect(other.calls.create({ ...request, trunk_id: 'other' }, unknownTrunk)).rejects.toMatchObject({
      code: 'not_found',
      outcome: 'refused',
    });
    await until(() => names(first.call.id).includes('hangup'));
  });

  it('a busy number ends as busy', async () => {
    const { call } = await service.dial('attempt-2', PLAN.busy, FROM, 'sim');
    const hangup = await until(() => eventsOf(call.id).find((e) => e.event === 'hangup'));
    expect(hangup).toMatchObject({ status: 'busy', sip_status: 486, answered: false });
  });

  it('answers an inbound call', async () => {
    await trunk.dial(DID);
    const status = (await until(() => events.find((e) => e.event === 'inbound-status'))) as InboundStatusCallback;
    expect(status).toMatchObject({ did: DID, status: 'completed', client_ref: 'in-1' });
    expect(calls.has(status.call_id)).toBe(true);
  });

  it('refuses a socket or a callback that the edge did not sign', async () => {
    const headers = { connection: 'Upgrade', upgrade: 'websocket', 'sec-websocket-version': '13', 'sec-websocket-key': 'AAAAAAAAAAAAAAAAAAAAAA==' };
    const { request } = await import('node:http');
    const status = await new Promise((resolve) => {
      request(`${publicUrl}/media`, { headers }, (res) => resolve(res.statusCode)).end();
    });
    expect(status).toBe(401);
    expect((await fetch(`${publicUrl}/events`, { method: 'POST', body: '{}' })).status).toBe(401);
  });

  it('gets everything back after a crash: the call it lost, and its trunks through edge-started', async () => {
    const { call, bootId } = await service.dial('attempt-3', PLAN.tone, FROM, 'sim');
    await until(() => names(call.id).includes('answer') && calls.get(call.id));
    // The edge journals an answered call a moment after the answer.
    await new Promise((resolve) => setTimeout(resolve, 500));
    await edge.crash();
    await edge.start();
    const hangup = await until(() => eventsOf(call.id).find((e) => e.event === 'hangup'));
    expect(hangup).toMatchObject({ status: 'completed', reason: 'edge_restart', ended_by: 'system' });
    await until(() => restarts.length > 0 && service.sync.status().state === 'synced');
    expect(restarts).toEqual([bootId]);
    expect(await onEdge()).toEqual({ trunks: ['sim'], numbers: { [DID]: 'sim' } });
    // The check that runs every few minutes cannot have been it.
    expect(service.sync.status().nextRunAt!.getTime()).toBeGreaterThan(Date.now() + 60_000);

    // Asked with the old boot id, the new process is never told to dial, although its trunk is there.
    const request = { to: PLAN.tone, from: FROM, trunk_id: 'sim', stream_url: `${publicUrl.replace('http', 'ws')}/media`, client_ref: 'attempt-3' };
    const repeat = service.gossip.calls.create(request, { idempotencyKey: 'attempt-3', expectedBootId: bootId! });
    await expect(repeat).rejects.toMatchObject({ code: 'boot_changed', outcome: 'unknown' });

    const next = await service.dial('attempt-4', PLAN.busy, FROM, 'sim');
    expect(next.bootId).not.toBe(bootId);
    await until(() => names(next.call.id).includes('hangup'));
  });

  it('does not call twice when the edge restarts between the health check and the repeat', { timeout: 60_000 }, async () => {
    const posts: string[] = [];
    const restartAfterHealth: typeof fetch = async (url, init) => {
      const post = init?.method === 'POST';
      if (post) posts.push(String(new Headers(init.headers).get('x-gossip-expected-boot-id')));
      const response = await fetch(url, init);
      // The answer to the dial is lost, which makes the client ask again.
      if (post && posts.length === 1) throw new TypeError('fetch failed', { cause: { code: 'ECONNRESET' } });
      if (!post && posts.length === 1) {
        await until(() => events.some((e) => e.event === 'answer' && e.client_ref === 'attempt-5'));
        await edge.crash();
        await edge.start();
        // With its trunk back, the new process would dial.
        await vi.waitFor(async () => expect((await onEdge()).trunks).toContain('sim'), { timeout: 15_000 });
      }
      return response;
    };
    const { boot_id: bootId } = await look.health();
    const client = new GossipClient({ baseUrl: edge.control, token: TOKEN, fetch: restartAfterHealth });
    await client.health(); // a boot id to compare with
    const request = { to: PLAN.tone, from: FROM, trunk_id: 'sim', stream_url: `${publicUrl.replace('http', 'ws')}/media`, client_ref: 'attempt-5' };
    const error = await client.calls.create(request, { idempotencyKey: 'attempt-5', recoverMs: 40_000 }).catch((e: unknown) => e);
    expect(posts).toEqual(['null', bootId]);
    expect(error).toMatchObject({ outcome: 'unknown', bootIdBeforeDial: undefined });
    expect(await edge.metric('sip_control_idempotency_hits_total', 'boot_id_mismatch')).toBe(1);
    expect(await edge.metric('sip_invites_total', 'outbound')).toBe(0);
    // The one call there was, which ended with its process.
    const lost = await until(() => events.find((e) => e.event === 'hangup' && e.client_ref === 'attempt-5'));
    expect(lost).toMatchObject({ reason: 'edge_restart' });
    expect(new Set(events.flatMap((e) => ('call_id' in e && e.client_ref === 'attempt-5' ? [e.call_id] : []))).size).toBe(1);
  });
});

describe('TrunkSync', () => {
  const wanted = new Map<string, TrunkConfig>();
  const numbers = new Map<string, string>();
  const boots: [string, string][] = [];
  let sync: TrunkSync;

  beforeAll(async () => {
    wanted.set('a', trunk.config()).set('b', trunk.config({ max_channels: 2 }));
    numbers.set(DID, 'a').set(DID_2, 'b');
    // Nobody passes callbacks on to this one: edge-started is suppressed.
    sync = new TrunkSync({
      client: new GossipClient({ baseUrl: edge.control, token: TOKEN }),
      consumer: CONSUMER,
      source: async () => ({
        trunks: [...wanted].map(([id, config]) => ({ id, config })),
        dids: [...numbers].map(([number, trunk_id]) => ({ number, config: { trunk_id } })),
      }),
      checkIntervalMs: 1_000,
      retryBaseMs: 100,
      retryMaxMs: 500,
      onBootChange: (a, b) => void boots.push([a, b]),
    });
    sync.start();
    expect(await sync.requestSync()).toMatchObject({ outcome: 'complete', problems: 0 });
  });
  afterAll(() => sync.stop());

  it('replaced what was there before', async () => {
    expect(await onEdge()).toEqual({ trunks: ['a', 'b'], numbers: { [DID]: 'a', [DID_2]: 'b' } });
  });

  it('its checks leave the trunks of the edge untouched', async () => {
    const before = await look.trunks.listAll();
    const last = sync.status().lastCompleteAt!.getTime();
    await until(() => sync.status().lastCompleteAt!.getTime() > last + 2_500);
    expect(await look.trunks.listAll()).toEqual(before);
    // Neither does a forced push with the same data.
    expect((await sync.requestSync({ force: true })).pushed).toBe(2);
    expect(await look.trunks.listAll()).toEqual(before);
  });

  it('finds a crash with its safety check alone', async () => {
    const old = (await look.health()).boot_id;
    await edge.crash();
    await until(() => sync.status().state === 'failing');
    await edge.start();
    await until(() => boots.length > 0 && sync.status().state === 'synced');
    expect(boots).toEqual([[old, (await look.health()).boot_id]]);
    expect(await onEdge()).toEqual({ trunks: ['a', 'b'], numbers: { [DID]: 'a', [DID_2]: 'b' } });
  });

  it('edits, rotates a password, moves a number and deletes', async () => {
    const digest = (password: string) => trunk.config({ auth: { mode: 'digest', username: 'u', password } });
    wanted.set('a', digest('one'));
    expect(await sync.requestSync()).toMatchObject({ pushed: 1, problems: 0 });
    const first = await look.trunks.get('a');
    wanted.set('a', digest('two'));
    expect(await sync.requestSync()).toMatchObject({ pushed: 1, problems: 0 });
    // The edge took the new password for a change, although nothing else shows it.
    expect((await look.trunks.get('a')).updated_at).not.toBe(first.updated_at);

    wanted.delete('b');
    wanted.set('c', trunk.config());
    numbers.set(DID_2, 'c');
    expect(await sync.requestSync()).toMatchObject({ pushed: 2, deleted: 1, problems: 0 });
    expect(await onEdge()).toEqual({ trunks: ['a', 'c'], numbers: { [DID]: 'a', [DID_2]: 'c' } });
  });

  it('repairs a password that somebody else set', async () => {
    const other = trunk.config({ auth: { mode: 'digest', username: 'u', password: 'not ours' } });
    const theirs = (await look.trunks.put('a', other)).value.updated_at;
    await vi.waitFor(async () => expect((await look.trunks.get('a')).updated_at).not.toBe(theirs), { timeout: 5_000 });
    const repaired = await look.trunks.get('a');
    // Ours again: pushing it once more changes nothing.
    expect((await look.trunks.put('a', wanted.get('a')!)).value).toEqual(repaired);
  });

  it('one bad trunk does not hold up the others', async () => {
    wanted
      .set('bad', trunk.config({ max_channels: 0 }))
      .set('nowhere', trunk.config({ host: 'does-not-exist.invalid' }))
      .set('good', trunk.config());
    expect(await sync.requestSync()).toMatchObject({ outcome: 'complete', problems: 2 });
    const problems = Object.fromEntries(sync.status().problems.map((p) => [p.id, p]));
    expect(problems['bad']).toMatchObject({ status: 'rejected', code: 'invalid_request', field: 'max_channels' });
    expect(problems['nowhere']).toMatchObject({ status: 'rejected', code: 'invalid_trunk_host', problem: 'no_addresses' });
    expect((await onEdge()).trunks).toEqual(['a', 'c', 'good']);
  });
});

describe('the token of another consumer', () => {
  it.each(['with trunks', 'empty'])('on an edge %s: asks for its health, and writes nothing', async (what) => {
    for (const { number } of await look.dids.listAll()) await look.dids.delete(number);
    for (const { id } of await look.trunks.listAll()) await look.trunks.delete(id);
    if (what === 'with trunks') await look.trunks.put('theirs', trunk.config());
    expect((await look.health()).consumer).toBe(CONSUMER);

    const requests: string[] = [];
    const errors: string[] = [];
    const sync = new TrunkSync({
      client: new GossipClient({
        baseUrl: edge.control,
        token: TOKEN,
        fetch: (url, init) => {
          requests.push(`${init?.method} ${new URL(String(url)).pathname}`);
          return fetch(url, init);
        },
      }),
      consumer: 'voice-core',
      source: async () => ({ trunks: [{ id: 'ours', config: trunk.config() }], dids: [{ number: DID, config: { trunk_id: 'ours' } }] }),
      onError: (_error, { phase }) => void errors.push(phase),
    });
    sync.start();
    expect((await sync.requestSync()).outcome).toBe('wrong_consumer');
    expect((await sync.requestSync({ force: true })).outcome).toBe('wrong_consumer');
    await sync.stop();
    expect(new Set(requests)).toEqual(new Set(['GET /v1/health']));
    expect(new Set(errors)).toEqual(new Set(['consumer']));
    expect(await onEdge()).toEqual({ trunks: what === 'empty' ? [] : ['theirs'], numbers: {} });
  });
});
