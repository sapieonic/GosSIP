/** The media module against the real edge and the simulated trunk. */
import { createServer, type Server } from 'node:http';
import { type AddressInfo, connect, createServer as createTcpServer, type Server as TcpServer, type Socket } from 'node:net';
import { afterAll, beforeAll, describe, expect, it } from 'vitest';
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
import { schemaProblem } from '../media/schema.js';
import { FROM, PLAN, RealEdge, SimTrunk, TOKEN, until } from './harness.js';

const WINDOW_MS = 3_000;
const { echo: ECHO, farEndBye: FAR_END_BYE, tone: TONE, dtmf: DTMF } = PLAN;
/** Answers, and is on hold from 1 s to 5 s after that. */
const HOLD = PLAN.hold;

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

let edge: RealEdge;
let trunk: SimTrunk;
let http: Server;
let streamUrl = '';
/** The same through {@link Network}. */
let slowUrl = '';
let refuseUpgrades = false;
const wires: Wire[] = [];
const callbacks: Callback[] = [];
const registry = new MediaCallRegistry({ reconnectWindowMs: WINDOW_MS });
const ended: MediaCallEnded[] = [];
registry.on('ended', (e) => ended.push(e));
/** The replica that new sockets go to. */
let replica = registry;
/** Whether a closed replica still accepts upgrades: what docs/media.md says not to do. */
let acceptWhenClosed = false;
/** Upgrades seen, refused ones included. */
let upgrades = 0;

const request = async (method: string, path: string, body?: unknown): Promise<Record<string, unknown>> => {
  const response = await fetch(edge.control + path, {
    method,
    headers: { authorization: `Bearer ${TOKEN}`, 'content-type': 'application/json' },
    ...(body === undefined ? {} : { body: JSON.stringify(body) }),
  });
  const text = await response.text();
  if (!response.ok) throw new Error(`${method} ${path}: ${response.status} ${text}`);
  return text ? (JSON.parse(text) as Record<string, unknown>) : {};
};

const metric = (name: string, labels = ''): Promise<number> => edge.metric(name, labels);

/** Stands between the edge and us, and can hold back what goes through without closing anything. */
class Network {
  /** Nothing gets through to the edge, or in either direction. */
  stalled: 'no' | 'to edge' | 'both' = 'no';
  readonly #late: Array<() => void> = [];
  readonly #sockets = new Set<Socket>();
  readonly #server: TcpServer;

  constructor(target: number) {
    this.#server = createTcpServer((edgeSide) => {
      const ourSide = connect(target, '127.0.0.1');
      this.#join(edgeSide, ourSide, () => this.stalled === 'both');
      this.#join(ourSide, edgeSide, () => this.stalled !== 'no');
    });
  }
  async listen(): Promise<number> {
    await new Promise<void>((resolve) => this.#server.listen(0, '127.0.0.1', resolve));
    return (this.#server.address() as AddressInfo).port;
  }
  /** Everything that was held back arrives at once. */
  recover(): void {
    this.stalled = 'no';
    for (const deliver of this.#late.splice(0)) deliver();
  }
  /** The connections so far are dead, and neither end is told. New ones work. */
  replace(): void {
    this.#late.length = 0;
    for (const socket of this.#sockets) socket.removeAllListeners().on('error', () => undefined).resume();
    this.stalled = 'no';
  }
  close(): void {
    this.#server.close();
    for (const socket of this.#sockets) socket.destroy();
  }
  #join(from: Socket, to: Socket, isStalled: () => boolean): void {
    this.#sockets.add(from);
    from.on('data', (data) => {
      if (isStalled()) this.#late.push(() => to.write(data));
      else to.write(data);
    });
    from.on('error', () => to.destroy());
    from.on('close', () => to.destroy());
  }
}
let network: Network;

async function dial(to: string, url = streamUrl): Promise<{ id: string; call: MediaCall }> {
  const body = { to, from: FROM, trunk_id: 'sim', stream_url: url, stream_params: { test: 'media' } };
  const { id } = (await request('POST', '/v1/calls', body)) as { id: string };
  return { id, call: await until(() => registry.get(id)) as MediaCall };
}

describe('against the real edge', () => {
  beforeAll(async () => {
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
    const { port } = http.address() as AddressInfo;
    const consumer = `127.0.0.1:${port}`;
    streamUrl = `ws://${consumer}/media`;
    network = new Network(port);
    slowUrl = `ws://127.0.0.1:${await network.listen()}/media`;

    edge = await RealEdge.prepare(consumer, '15000-15099', {
      GOSSIP_STREAM_RECONNECT_WINDOW: `${WINDOW_MS / 1000}s`,
      GOSSIP_CONSUMER_AGENCY_ALLOWED_URL_PREFIXES: [consumer, new URL(slowUrl).host].map((h) => `http://${h}/,ws://${h}/`).join(),
    });
    trunk = await SimTrunk.start(edge.sip);
    await edge.start();
    await request('PUT', '/v1/trunks/sim', trunk.config());
  });

  afterAll(async () => {
    registry.close();
    await edge?.dispose();
    await trunk?.stop();
    network?.close();
    http?.closeAllConnections();
    http?.close();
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

  it('clears on barge-in, and refuses audio that would push out what waits', { timeout: 30_000 }, async () => {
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

    // Twice in the same moment, so that the second one is 1 s too much.
    const audio = Buffer.alloc(1_500 * 8, 0x55);
    expect([call.sendAudio(audio), call.sendAudio(audio)]).toEqual(['sent', 'queue_full']);
    call.clear(); // makes room at once
    expect(call.sendAudio(Buffer.alloc(2_000 * 8, 0x55))).toBe('sent');
    call.sendMark('all of it');
    await until(() => marks.length === 3, 3_000);
    expect(marks.at(-1)).toMatchObject({ name: 'all of it', cleared: false });
    expect(await metric('sip_media_ws_dropped_frames_total', 'to_trunk')).toBe(0);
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

  /** 160 bytes that say which frame of a clip they are. Never silence. */
  const numbered = (frames: number): Buffer =>
    Buffer.concat(Array.from({ length: frames }, (_, i) => Buffer.alloc(160, Buffer.from([1 + (i >> 7), 1 + (i & 127)]))));
  const numbersIn = (heard: AudioEvent[]): number[] =>
    heard.map(({ audio }) => (audio[0]! - 1) * 128 + audio[1]! - 1).filter((n) => n >= 0 && n < 1000);

  it('plays every frame of a clip although the network stalls for 3 s in the middle', { timeout: 30_000 }, async () => {
    const { id, call } = await dial(ECHO, slowUrl);
    const droppedToTrunk = () => metric('sip_media_ws_dropped_frames_total', 'to_trunk');
    const before = await droppedToTrunk();
    const heard: AudioEvent[] = [];
    call.on('audio', (e) => heard.push(e));
    const { done } = call.playClip(numbered(300), { leadMs: 1_500 });
    await until(() => numbersIn(heard).length > 50);
    network.stalled = 'to edge';
    await new Promise((resolve) => setTimeout(resolve, 3_000));
    network.recover();
    expect(await done).toEqual({ outcome: 'played', playedMs: 6_000 });
    // All of it was sent, and the edge played all of what it got.
    expect(call.stats).toMatchObject({ audioBytesSent: 300 * 160, audioBytesRefused: 0 });
    expect((await droppedToTrunk()) - before).toBe(0);
    // It comes back in order. The way back may lose a frame: the edge's jitter buffer drops one, at
    // most once a second, when the trunk's packets came in unevenly (internal/rtp/jitter.go, "shrink").
    await until(() => numbersIn(heard).some((n) => n >= 298));
    const numbers = numbersIn(heard);
    expect(numbers).toEqual([...new Set(numbers)].sort((a, b) => a - b));
    expect(numbers.length).toBeGreaterThanOrEqual(300 - 6);
    // It drops single frames. Two in a row are a chunk that got lost on the way there. The wait above
    // may end before the last frame is back.
    const missing = Array.from({ length: 299 }, (_, n) => n).filter((n) => !numbers.includes(n));
    expect(missing.filter((n) => missing.includes(n + 1))).toEqual([]);
    await request('DELETE', `/v1/calls/${id}`);
    await until(() => ended.some((e) => e.callId === id));
  });

  it('gets a call back whose connection died without a word', { timeout: 40_000 }, async () => {
    const { id, call } = await dial(ECHO, slowUrl);
    const seen: string[] = [];
    call.on('interrupted', () => seen.push('interrupted'));
    call.on('resumed', () => seen.push('resumed'));
    network.replace();
    const lost = call.playClip(Buffer.alloc(80_000, 0x66));
    // The edge notices by its pings: every 5 s, and 10 s for the answer.
    await until(() => seen.includes('resumed'), 18_000);
    expect(seen).toEqual(['interrupted', 'resumed']);
    expect(await lost.done).toEqual({ outcome: 'ended', playedMs: 0 });
    expect((await call.playClip(Buffer.alloc(800, 0x55)).done).outcome).toBe('played');
    await request('DELETE', `/v1/calls/${id}`);
    await until(() => ended.some((e) => e.callId === id));
    expect(ended.filter((e) => e.callId === id)).toMatchObject([{ cause: 'stop' }]);
  });

  it('is told nothing of a hold but a jump in time, as documented', { timeout: 30_000 }, async () => {
    const { id, call } = await dial(HOLD);
    const heard: AudioEvent[] = [];
    const jumps: number[] = [];
    call.on('audio', (e) => {
      const before = heard.at(-1);
      if (before) jumps.push(e.timestamp - before.timestamp - 20 * (e.lostFrames + 1));
      heard.push(e);
    });
    await new Promise((resolve) => setTimeout(resolve, 2_000));
    const count = heard.length;
    const { outcome } = await call.playClip(numbered(75)).done;
    expect(outcome).toBe('played'); // to nobody
    expect(call.isConnected).toBe(true);
    expect(heard).toHaveLength(count);

    await until(() => heard.length > count + 25);
    const [jump, ...others] = jumps.filter((ms) => ms !== 0);
    expect(jump).toBeGreaterThan(3_000);
    expect(jump).toBeLessThan(5_000);
    expect(others).toEqual([]);
    expect(numbersIn(heard)).toEqual([]);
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
    expect(edge.log.filter((l) => l.includes('"level":"ERROR"'))).toEqual([]);
  });
});
