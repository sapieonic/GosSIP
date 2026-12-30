/**
 * The media module against the real edge and the simulated trunk, both built from this repository
 * and run on loopback. It needs the Go toolchain and takes about a minute with a cold build cache, so it runs only
 * when asked for:
 *
 *     GOSSIP_MEDIA_EDGE_TEST=1 npx vitest run test/media/edge.test.ts
 */
import { execFileSync, spawn, type ChildProcess } from 'node:child_process';
import { mkdirSync, mkdtempSync, rmSync } from 'node:fs';
import { createServer, type Server } from 'node:http';
import { createServer as createTcpServer, type AddressInfo } from 'node:net';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { createInterface } from 'node:readline';
import { fileURLToPath } from 'node:url';
import { afterAll, beforeAll, describe, expect, it, vi } from 'vitest';
import { WebSocketServer, type WebSocket } from 'ws';
import {
  MEDIA_SUBPROTOCOL,
  MediaCallRegistry,
  type AudioEvent,
  type CallMarkEvent,
  type ClipResult,
  type DtmfFrame,
  type MediaCall,
  type MediaCallEnded,
} from '../../src/media/index.js';
import { schemaProblem } from './schema.js';

const repo = join(dirname(fileURLToPath(import.meta.url)), '../../../..');
const TOKEN = 'gtk_media_test_token_0123456789abcdefghijklmnop';
const WINDOW_MS = 3_000;
// The simulated trunk's numbering plan (test/simtrunk/plan).
const ECHO = '+919990000001';
const FAR_END_BYE = '+919990000007';
const TONE = '+919990000008';
const DTMF = '+919990000010';

interface Wire {
  socket: WebSocket;
  frames: Array<Record<string, unknown>>;
}
interface Callback {
  event: string;
  call_id: string;
  status?: string;
  reason?: string | null;
}

let work = '';
let edge: ChildProcess;
let trunk: ChildProcess;
let http: Server;
let control = '';
let ops = '';
let streamUrl = '';
let refuseUpgrades = false;
/** Upgrades seen, refused ones included. */
let upgrades = 0;
const edgeLog: string[] = [];
const wires: Wire[] = [];
const callbacks: Callback[] = [];
const registry = new MediaCallRegistry({ reconnectWindowMs: WINDOW_MS });
const ended: MediaCallEnded[] = [];
registry.on('ended', (e) => ended.push(e));
/** The replica that new sockets go to. */
let replica = registry;
/** Whether a closed replica still accepts upgrades: what docs/media.md says not to do. */
let acceptWhenClosed = false;

const freePort = async (): Promise<number> => {
  const server = createTcpServer().listen(0, '127.0.0.1');
  await new Promise((resolve) => server.once('listening', resolve));
  const { port } = server.address() as AddressInfo;
  await new Promise((resolve) => server.close(resolve));
  return port;
};

const request = async (method: string, path: string, body?: unknown): Promise<Record<string, unknown>> => {
  const response = await fetch(control + path, {
    method,
    headers: { authorization: `Bearer ${TOKEN}`, 'content-type': 'application/json' },
    ...(body === undefined ? {} : { body: JSON.stringify(body) }),
  });
  const text = await response.text();
  if (!response.ok) throw new Error(`${method} ${path}: ${response.status} ${text}`);
  return text ? (JSON.parse(text) as Record<string, unknown>) : {};
};

/** The sum of a counter's series whose labels contain `labels`. */
const metric = async (name: string, labels = ''): Promise<number> => {
  const text = await (await fetch(`${ops}/metrics`)).text();
  return text
    .split('\n')
    .filter((line) => line.startsWith(`${name}{`) && line.includes(labels))
    .reduce((sum, line) => sum + Number(line.slice(line.lastIndexOf(' ') + 1)), 0);
};

const until = <T>(what: () => T, timeout = 15_000): Promise<T> =>
  vi.waitFor(
    () => {
      const value = what();
      if (!value) throw new Error(`not yet: ${what.toString()}`);
      return value;
    },
    { timeout, interval: 20 },
  );

async function dial(to: string): Promise<{ id: string; call: MediaCall }> {
  const body = { to, from: '+918045671234', trunk_id: 'sim', stream_url: streamUrl, stream_params: { test: 'media' } };
  const { id } = (await request('POST', '/v1/calls', body)) as { id: string };
  return { id, call: await until(() => registry.get(id)) as MediaCall };
}

describe.runIf(process.env.GOSSIP_MEDIA_EDGE_TEST)('against the real edge', () => {
  beforeAll(async () => {
    work = mkdtempSync(join(tmpdir(), 'gossip-sdk-media-'));
    for (const dir of ['spool', 'clips']) mkdirSync(join(work, dir));
    execFileSync('go', ['build', '-o', work, './cmd/gossip', './test/simtrunk/cmd/gossip-simtrunk'], { cwd: repo });

    http = createServer((req, res) => {
      let body = '';
      req.on('data', (part) => (body += part));
      req.on('end', () => {
        const callback = JSON.parse(body) as Callback;
        callbacks.push(callback);
        if (callback.event === 'hangup') registry.hangup(callback.call_id, callback.reason ?? null);
        res.writeHead(204).end();
      });
    });
    const sockets = new WebSocketServer({
      noServer: true,
      maxPayload: 256 * 1024,
      handleProtocols: (offered) => (offered.has(MEDIA_SUBPROTOCOL) ? MEDIA_SUBPROTOCOL : false),
    });
    http.on('upgrade', (req, socket, head) => {
      upgrades++;
      if (refuseUpgrades || (replica.isClosed && !acceptWhenClosed)) {
        socket.end('HTTP/1.1 503 Service Unavailable\r\nConnection: close\r\n\r\n');
        return;
      }
      sockets.handleUpgrade(req, socket, head, (ws) => {
        const wire: Wire = { socket: ws, frames: [] };
        ws.on('message', (data) => wire.frames.push(JSON.parse(String(data)) as Record<string, unknown>));
        wires.push(wire);
        replica.accept(ws);
      });
    });
    await new Promise<void>((resolve) => http.listen(0, '127.0.0.1', resolve));
    const consumer = `127.0.0.1:${(http.address() as AddressInfo).port}`;
    streamUrl = `ws://${consumer}/media`;

    const [controlPort, opsPort, sipPort] = [await freePort(), await freePort(), await freePort()];
    control = `http://127.0.0.1:${controlPort}`;
    ops = `http://127.0.0.1:${opsPort}`;
    trunk = spawn(
      join(work, 'gossip-simtrunk'),
      ['-ip', '127.0.0.2', '-port', '0', '-hook', '127.0.0.1:0', '-target', `127.0.0.1:${sipPort}`],
      { stdio: ['ignore', 'pipe', 'ignore'] },
    );
    const line = await new Promise<string>((resolve) => {
      createInterface({ input: trunk.stdout! }).once('line', resolve);
    });
    const listening = JSON.parse(line) as { udp: string };

    edge = spawn(join(work, 'gossip'), [], {
      stdio: ['ignore', 'pipe', 'pipe'],
      env: {
        PATH: process.env.PATH,
        HOME: work,
        GOSSIP_EXTERNAL_IP: '127.0.0.1',
        GOSSIP_BIND_IP: '127.0.0.1',
        GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP: 'true',
        GOSSIP_ALLOW_PRIVATE_TRUNK_HOSTS: 'true',
        GOSSIP_ALLOW_LOOPBACK_CONSUMER_HOSTS: 'true',
        GOSSIP_ALLOW_INSECURE_URLS: 'true',
        GOSSIP_SIP_UDP_PORT: String(sipPort),
        GOSSIP_SIP_TCP_PORT: String(sipPort),
        // Below the ephemeral range, and apart from the ranges the Go suites use.
        GOSSIP_RTP_PORTS: '15000-15099',
        GOSSIP_CONTROL_ADDR: `127.0.0.1:${controlPort}`,
        GOSSIP_OPS_ADDR: `127.0.0.1:${opsPort}`,
        GOSSIP_ADMIN_TOKEN: 'gat_media_test_admin_token_0123456789abcdefghij',
        GOSSIP_GLOBAL_CHANNELS: '10',
        GOSSIP_STREAM_RECONNECT_WINDOW: `${WINDOW_MS / 1000}s`,
        GOSSIP_DRAIN_DEADLINE: '1s',
        GOSSIP_SPOOL_DIR: join(work, 'spool'),
        GOSSIP_CLIPS_DIR: join(work, 'clips'),
        GOSSIP_CONSUMERS: 'agency',
        GOSSIP_CONSUMER_AGENCY_TOKENS: TOKEN,
        GOSSIP_CONSUMER_AGENCY_CALLBACK_SECRETS: 'gsk_media_test_secret_0123456789abcdefghijklmnop',
        GOSSIP_CONSUMER_AGENCY_CALLBACK_URL: `http://${consumer}/events`,
        GOSSIP_CONSUMER_AGENCY_INBOUND_OFFER_URL: `http://${consumer}/offers`,
        GOSSIP_CONSUMER_AGENCY_ALLOWED_URL_PREFIXES: `http://${consumer}/,ws://${consumer}/`,
        GOSSIP_CONSUMER_AGENCY_RESERVED_CHANNELS: '1',
        GOSSIP_CONSUMER_AGENCY_MAX_CHANNELS: '5',
        GOSSIP_CONSUMER_AGENCY_CPS: '20',
      },
    });
    for (const stream of [edge.stdout!, edge.stderr!]) {
      createInterface({ input: stream }).on('line', (text) => edgeLog.push(text));
    }
    await until(() => {
      if (edge.exitCode !== null) throw new Error(`the edge exited:\n${edgeLog.join('\n')}`);
      return edgeLog.some((text) => text.includes('"msg":"ready"'));
    }, 30_000);
    await request('PUT', '/v1/trunks/sim', {
      host: '127.0.0.2',
      port: Number(listening.udp.split(':')[1]),
      transport: 'udp',
      auth: { mode: 'ip' },
      number_format: 'e164_plus',
      caller_id_header: 'from',
      max_channels: 5,
      cps: 20,
      options: { enabled: false },
    });
  }, 300_000);

  afterAll(async () => {
    registry.close();
    for (const child of [edge, trunk]) {
      if (child && child.exitCode === null) {
        const exited = new Promise((resolve) => child.once('exit', resolve));
        child.kill('SIGKILL');
        await exited;
      }
    }
    http?.closeAllConnections();
    http?.close();
    if (work) rmSync(work, { recursive: true, force: true });
  });

  it('carries audio both ways, plays a clip without loss and ends on DELETE', { timeout: 30_000 }, async () => {
    const { id, call } = await dial(ECHO);
    expect(call.start).toMatchObject({ call_id: id, to: ECHO, stream_params: { test: 'media' }, timestamp: 0 });
    const heard: AudioEvent[] = [];
    call.on('audio', (e) => heard.push(e));

    const begun = performance.now();
    const result = await call.playClip(Buffer.alloc(5_000 * 8 + 5, 0x55)).done;
    const took = performance.now() - begun;
    expect(result).toEqual({ outcome: 'played', playedMs: 5000 });
    expect(took).toBeGreaterThan(4_900);
    expect(took).toBeLessThan(6_500);
    // The trunk echoes: the clip came back through the edge.
    await until(() => heard.filter((e) => e.audio.every((b) => b === 0x55)).length >= 240);
    expect(heard.every((e) => e.audio.length === 160 && e.lostFrames === 0)).toBe(true);

    await request('DELETE', `/v1/calls/${id}`);
    await until(() => ended.some((e) => e.callId === id));
    await until(() => callbacks.some((c) => c.event === 'hangup' && c.call_id === id));
    expect(ended.filter((e) => e.callId === id)).toMatchObject([{ cause: 'stop', reason: 'consumer_hangup' }]);

    expect(await metric('sip_media_ws_dropped_frames_total')).toBe(0);
    expect(await metric('sip_media_ws_invalid_frames_total')).toBe(0);
  });

  it('clears on barge-in, and overflows exactly when it says so', { timeout: 30_000 }, async () => {
    const { id, call } = await dial(TONE);
    const marks: CallMarkEvent[] = [];
    const errors: string[] = [];
    call.on('mark', (e) => marks.push(e));
    call.on('error', (e) => errors.push(e.code));
    call.sendMark('at once'); // nothing is queued before it
    call.sendAudio(Buffer.alloc(1_900 * 8, 0x55));
    call.sendMark('late');
    call.clear();
    await until(() => marks.length === 2, 1_000);
    expect(marks).toEqual([
      { name: 'at once', cleared: false, source: 'edge' },
      { name: 'late', cleared: true, source: 'edge' },
    ]);
    expect(errors).toEqual([]);

    // 1 s more than the edge keeps.
    for (let i = 0; i < 2; i++) expect(call.sendAudio(Buffer.alloc(1_500 * 8, 0x55))).toBe('sent');
    expect(errors).toEqual(['playout_overflow']);
    await vi.waitFor(async () => {
      const dropped = await metric('sip_media_ws_dropped_frames_total', 'to_trunk');
      expect(dropped).toBeGreaterThanOrEqual(45);
      expect(dropped).toBeLessThanOrEqual(50);
    });
    await request('DELETE', `/v1/calls/${id}`);
    await until(() => ended.some((e) => e.callId === id));
  });

  it('delivers digits', { timeout: 30_000 }, async () => {
    const { id, call } = await dial(DTMF);
    const digits: DtmfFrame[] = [];
    call.on('dtmf', (e) => digits.push(e));
    await until(() => digits.length === 4);
    expect(digits.map((d) => d.digit).join('')).toBe('123#');
    await request('DELETE', `/v1/calls/${id}`);
    await until(() => ended.some((e) => e.callId === id));
  });

  it('rides through a dropped socket: queued audio is gone, marks come back once', { timeout: 30_000 }, async () => {
    const { id, call } = await dial(ECHO);
    const seen: string[] = [];
    const heard: AudioEvent[] = [];
    call.on('mark', (e) => seen.push(`mark ${e.name} ${e.cleared} ${e.source}`));
    call.on('interrupted', (e) => seen.push(`interrupted ${e.closeCode}`));
    call.on('resumed', () => seen.push('resumed'));
    call.on('audio', (e) => heard.push(e));
    await until(() => heard.length > 10);

    const first = wires.at(-1)!;
    const clip = call.playClip(Buffer.alloc(4_000 * 8, 0x66));
    call.sendMark('pending');
    await until(() => heard.some((e) => e.audio.includes(0x66)));
    first.socket.terminate();
    await until(() => seen.includes('resumed'));
    expect((await clip.done).outcome).toBe('ended');
    const second = wires.at(-1)!;
    expect(second).not.toBe(first);

    const count = heard.length;
    await until(() => heard.length > count + 75); // 1.5 s, longer than the rest of the queue
    // What was queued at the drop is not played later.
    expect(heard.slice(-25).some((e) => e.audio.includes(0x66))).toBe(false);
    expect(seen).toEqual(['mark pending true sdk', 'interrupted 1006', 'resumed']);

    // On the wire: start, then the edge's echoes of the pending marks (the application's one and
    // the clip's), then the rest.
    const [start, ...rest] = second.frames;
    expect(start).toMatchObject({ event: 'start', resumed: true, call_id: id, sequence: 1 });
    expect(start?.previous_stream_id).toBe(first.frames[0]?.stream_id);
    expect(start?.timestamp).toBeGreaterThanOrEqual(first.frames.at(-1)?.timestamp as number);
    const echoes = rest.slice(0, rest.findIndex((f) => f.event !== 'mark'));
    expect(echoes.map((f) => f.name)).toContain('pending');
    expect(echoes.every((f) => f.cleared === true)).toBe(true);
    expect(rest.filter((f) => f.event === 'mark')).toEqual(echoes);

    // The call is as good as before.
    expect((await call.playClip(Buffer.alloc(800, 0x55)).done).outcome).toBe('played');
    await request('DELETE', `/v1/calls/${id}`);
    await until(() => ended.some((e) => e.callId === id));
  });

  it('plays a clip started on resumed, whatever became of the one before', { timeout: 30_000 }, async () => {
    const { id, call } = await dial(ECHO);
    let again: Promise<ClipResult> | undefined;
    call.on('resumed', () => (again = call.playClip(Buffer.alloc(2_000 * 8, 0x55)).done));
    const first = call.playClip(Buffer.alloc(4_000 * 8, 0x66));
    await until(() => call.queuedMs > 500);
    wires.at(-1)!.socket.terminate();
    expect(await (await until(() => again))).toEqual({ outcome: 'played', playedMs: 2000 });
    expect((await first.done).outcome).toBe('ended');
    // The edge did hold marks of the first clip over.
    expect(wires.at(-1)!.frames[1]).toMatchObject({ event: 'mark', cleared: true });
    await request('DELETE', `/v1/calls/${id}`);
    await until(() => ended.some((e) => e.callId === id));
  });

  it('ends once when no socket comes back', { timeout: 30_000 }, async () => {
    const { id } = await dial(TONE);
    refuseUpgrades = true;
    try {
      const dropped = performance.now();
      wires.at(-1)!.socket.close(1001);
      const hangup = await until(() => callbacks.find((c) => c.event === 'hangup' && c.call_id === id));
      expect(hangup).toMatchObject({ status: 'completed', reason: 'stream_lost' });
      expect(performance.now() - dropped).toBeGreaterThanOrEqual(WINDOW_MS - 100);
      // The callback comes before the grace period is over, which is what the margin is for.
      expect(ended.filter((e) => e.callId === id)).toMatchObject([{ cause: 'hangup', reason: 'stream_lost' }]);
      await new Promise((resolve) => setTimeout(resolve, 2_500));
      expect(ended.filter((e) => e.callId === id)).toHaveLength(1);
    } finally {
      refuseUpgrades = false;
    }
  });

  it('ends when the far end hangs up', { timeout: 30_000 }, async () => {
    const { id } = await dial(FAR_END_BYE);
    await until(() => ended.some((e) => e.callId === id));
    expect(ended.filter((e) => e.callId === id)).toMatchObject([{ cause: 'stop', reason: 'remote_hangup' }]);
  });

  /** A replica of the application with a log of its events. */
  const newReplica = (): { media: MediaCallRegistry; seen: string[] } => {
    const media = new MediaCallRegistry({ reconnectWindowMs: WINDOW_MS });
    const seen: string[] = [];
    media.on('call', (call) => seen.push(call.start.resumed ? 'call resumed' : 'call'));
    media.on('ended', ({ cause }) => seen.push(`ended ${cause}`));
    media.on('orphan', () => seen.push('orphan'));
    return { media, seen };
  };
  const dialTo = async (media: MediaCallRegistry): Promise<string> => {
    replica = media;
    const body = { to: TONE, from: '+918045671234', trunk_id: 'sim', stream_url: streamUrl };
    const { id } = (await request('POST', '/v1/calls', body)) as { id: string };
    await until(() => media.get(id));
    return id;
  };
  const hangupOf = (id: string): Callback | undefined =>
    callbacks.find((c) => c.event === 'hangup' && c.call_id === id);

  it('keeps a call that goes to another replica and comes back', { timeout: 40_000 }, async () => {
    const a = newReplica();
    const b = newReplica();
    try {
      const id = await dialTo(a.media);
      replica = b.media;
      wires.at(-1)!.socket.close(1001);
      await until(() => b.media.get(id));
      await until(() => a.seen.includes('ended lost'));
      expect(hangupOf(id)).toBeUndefined(); // the call is up, on B

      replica = a.media;
      wires.at(-1)!.socket.close(1001);
      const call = (await until(() => a.media.get(id))) as MediaCall;
      expect((await call.playClip(Buffer.alloc(8000, 0x55)).done).outcome).toBe('played');
      expect(a.seen).toEqual(['call', 'ended lost', 'call resumed']);
      expect(b.seen).toEqual(['call resumed']);
      expect(hangupOf(id)).toBeUndefined();

      await request('DELETE', `/v1/calls/${id}`);
      await until(() => a.seen.length === 4);
      expect(a.seen.at(-1)).toBe('ended stop');
      expect(await until(() => hangupOf(id))).toMatchObject({ reason: null });
    } finally {
      replica = registry;
      a.media.close();
      b.media.close();
    }
  });

  it('keeps a call while a closed replica refuses, until another one takes it', { timeout: 40_000 }, async () => {
    const a = newReplica();
    const b = newReplica();
    try {
      const id = await dialTo(a.media);
      const before = upgrades;
      a.media.close();
      await until(() => upgrades >= before + 3); // refused at 0, 0.25 and 0.75 s
      expect(hangupOf(id)).toBeUndefined();
      replica = b.media;
      await until(() => b.media.get(id)?.isConnected);
      expect(a.seen).toEqual(['call', 'ended shutdown']);
      expect(b.seen).toEqual(['call resumed']);
      await request('DELETE', `/v1/calls/${id}`);
      await until(() => hangupOf(id));
    } finally {
      replica = registry;
      b.media.close();
    }
  });

  it('loses a call at once if a closed replica accepts sockets, as documented', { timeout: 40_000 }, async () => {
    const a = newReplica();
    acceptWhenClosed = true;
    try {
      const id = await dialTo(a.media);
      const before = upgrades;
      const closed = performance.now();
      a.media.close();
      expect(await until(() => hangupOf(id))).toMatchObject({ reason: 'stream_lost' });
      expect(performance.now() - closed).toBeLessThan(WINDOW_MS / 2);
      expect(upgrades - before).toBe(5);
    } finally {
      acceptWhenClosed = false;
      replica = registry;
    }
  });

  it('saw only frames that match the schemas, and the edge saw no invalid one', async () => {
    const schemas: Record<string, string> = {
      start: 'ws-start.json',
      media: 'ws-media.json#/$defs/from_edge',
      dtmf: 'ws-dtmf.json',
      mark: 'ws-mark.json#/$defs/from_edge',
      stop: 'ws-stop.json',
    };
    const frames = wires.flatMap((w) => w.frames);
    expect(frames.length).toBeGreaterThan(500);
    for (const f of frames) expect(schemaProblem(schemas[f.event as string] ?? 'none', f)).toBeUndefined();
    expect(await metric('sip_media_ws_invalid_frames_total')).toBe(0);
    // Nothing in the edge's own log either.
    expect(edgeLog.filter((l) => l.includes('"level":"ERROR"'))).toEqual([]);
  });
});
