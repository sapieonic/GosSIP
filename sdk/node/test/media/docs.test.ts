import { EventEmitter, once } from 'node:events';
import { existsSync, readFileSync } from 'node:fs';
import * as nodeHttp from 'node:http';
import type { AddressInfo } from 'node:net';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import ts from 'typescript';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import * as ws from 'ws';
import { MEDIA_SUBPROTOCOL, MediaCallRegistry, type MediaCall } from '../../src/media/index.js';
import { FakeMedia } from '../../src/testing/media.js';
import { EdgePlayout, docsBlocks, resumedFrame, runSample, startFrame, stopFrame } from './support.js';

const root = join(dirname(fileURLToPath(import.meta.url)), '../..');
const { name } = JSON.parse(readFileSync(join(root, 'package.json'), 'utf8')) as { name: string };
// Development dependencies only for the Fastify variant.
const hasFastify = ['fastify', '@fastify/websocket'].every((id) => existsSync(join(root, 'node_modules', id)));
const hasFakeMedia = readFileSync(join(root, 'src/testing/index.ts'), 'utf8').includes("'./media.js'");

type Verify = (input: Record<string, unknown>) => Promise<unknown>;
const names = { consumer: 'agency', secrets: ['a secret'], nonceStore: {} };
const closers: Array<() => unknown> = [];
afterEach(async () => {
  for (const close of closers.splice(0)) await close();
});

/** The status of the answer to an upgrade, and the socket if it was 101. */
async function open(server: nodeHttp.Server, path: string): Promise<{ status: number; socket: ws.WebSocket }> {
  const socket = new ws.WebSocket(`ws://127.0.0.1:${(server.address() as AddressInfo).port}${path}`, MEDIA_SUBPROTOCOL);
  const status = await new Promise<number>((resolve) => {
    socket.on('error', () => resolve(0));
    socket.once('open', () => resolve(101));
    socket.once('unexpected-response', (_req, res) => {
      resolve(res.statusCode ?? 0);
      res.destroy();
    });
  });
  return { status, socket };
}

/** Whether a socket still echoes a moment later. Something written into it breaks it. */
async function survives(socket: ws.WebSocket): Promise<boolean> {
  await new Promise((resolve) => setTimeout(resolve, 100));
  if (socket.readyState !== ws.WebSocket.OPEN) return false;
  socket.send('still there?');
  const [answer] = (await once(socket, 'message')) as [Buffer];
  return String(answer) === 'still there?';
}
const echo = (socket: ws.WebSocket): unknown => socket.on('message', (data) => socket.send(String(data)));

/** Runs the set-up sample on a server that may have WebSockets of its own already. */
async function run(verify: Verify, server = nodeHttp.createServer()) {
  closers.push(() => {
    server.closeAllConnections();
    server.close();
  });
  const media = await runSample<MediaCallRegistry>(
    "server.on('upgrade'",
    { 'node:http': nodeHttp, ws, [name]: { MEDIA_SUBPROTOCOL, MediaCallRegistry, verifyRequest: verify } },
    { ...names, server, logger: undefined },
    'media',
  );
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  return { media, connect: (path = '/media?call=1') => open(server, path) };
}

describe('the code in docs/media.md', () => {
  // Against the declarations of the SDK, ws, Fastify and Node.js. Each block is a file of its own.
  it('fits the real types', () => {
    const declarations = `
      import type * as sdk from '${name}';
      ${hasFastify ? "declare const app: import('fastify').FastifyInstance;" : ''}
      declare const server: import('node:http').Server, logger: sdk.Logger;
      declare const consumer: string, secrets: string[], nonceStore: sdk.NonceStore;
      declare const event: sdk.HangupCallback, alaw: Buffer;
      declare function synthesise(text: string, signal: AbortSignal): AsyncIterable<Buffer>;
      declare const recogniser: { write(audio: Buffer): void }, menu: { press(digit: string): void };
      declare const prompts: { finished(name: string, cleared: boolean): void };
      declare const bot: { pause(): void; repeatLastPrompt(): void; dispose(): void };`;
    const blocks = docsBlocks.filter(
      (block) => (hasFastify || !block.includes('@fastify')) && (hasFakeMedia || !block.includes('FakeMedia')),
    );
    expect(blocks.length).toBeGreaterThanOrEqual(3);
    const files = new Map(
      blocks.map((block, i) => {
        const ambient = ['media: sdk.MediaCallRegistry', 'call: sdk.MediaCall']
          .filter((declaration) => !block.includes(`const ${declaration.split(':')[0]} =`))
          .map((declaration) => `declare const ${declaration};`);
        return [join(root, `test/media/docs-media-md-${i}.ts`), [declarations, ...ambient, block, 'export {};'].join('\n')];
      }),
    );
    const { config } = ts.readConfigFile(join(root, 'tsconfig.json'), ts.sys.readFile) as { config: object };
    const { options } = ts.parseJsonConfigFileContent(config, ts.sys, root);
    // Fragments: nothing reads their results.
    const compilerOptions = { ...options, noUnusedLocals: false, noUnusedParameters: false };
    const host = ts.createCompilerHost(compilerOptions);
    const { getSourceFile, fileExists } = host;
    host.fileExists = (path) => files.has(path) || fileExists(path);
    host.getSourceFile = (path, language, ...rest) => {
      const source = files.get(path);
      return source === undefined ? getSourceFile(path, language, ...rest) : ts.createSourceFile(path, source, language);
    };
    const program = ts.createProgram([...files.keys()], compilerOptions, host);
    const problems = [...files.keys()].flatMap((file) => ts.getPreEmitDiagnostics(program, program.getSourceFile(file)));
    expect(problems.map((d) => ts.flattenDiagnosticMessageText(d.messageText, '\n'))).toEqual([]);
  }, 30_000);

  it('accepts a verified socket', async () => {
    const verify = vi.fn(async () => ({ ok: true }));
    const { media, connect } = await run(verify);
    const calls: string[] = [];
    media.on('call', (call) => calls.push(call.callId));
    const { status, socket } = await connect();
    expect(status).toBe(101);
    expect(socket.protocol).toBe(MEDIA_SUBPROTOCOL);
    expect(verify).toHaveBeenCalledWith(
      expect.objectContaining({ method: 'GET', url: 'wss://bot.example.com/media?call=1', consumer: 'agency' }),
    );
    socket.send(JSON.stringify(startFrame()));
    await vi.waitFor(() => expect(calls).toHaveLength(1));
    socket.send(JSON.stringify(stopFrame(2)));
    socket.close();
    await once(socket, 'close');
  });

  it.each<[string, Verify, number]>([
    ['with a bad signature', async () => ({ ok: false, httpStatus: 401 }), 401],
    ['when the check says to try later', async () => ({ ok: false, httpStatus: 503 }), 503],
    // Without the try/catch this is an unhandled rejection, which ends the process.
    ['when the check throws', () => Promise.reject(new Error('nonce store down')), 503],
  ])('refuses a socket %s', async (_name, verify, expected) => {
    const { media, connect } = await run(verify);
    const accept = vi.spyOn(media, 'accept');
    expect((await connect()).status).toBe(expected);
    expect((await connect()).status).toBe(expected);
    expect(accept).not.toHaveBeenCalled();
  });

  it('refuses sockets once the registry is closed, also if that happens during the check', async () => {
    const gate = new EventEmitter();
    const { media, connect } = await run(async () => {
      queueMicrotask(() => gate.emit('checking'));
      await once(gate, 'go');
      return { ok: true };
    });
    const checking = once(gate, 'checking');
    const answer = connect();
    await checking;
    media.close();
    gate.emit('go');
    expect((await answer).status).toBe(503);
  });

  it('leaves the other WebSockets of the server alone', async () => {
    const server = nodeHttp.createServer();
    const carrier = new ws.WebSocketServer({ noServer: true });
    server.on('upgrade', (req, socket, head) => {
      if (req.url?.startsWith('/other-carrier')) carrier.handleUpgrade(req, socket, head, echo);
    });
    const verify = vi.fn(async () => ({ ok: false, httpStatus: 401 }));
    const { connect } = await run(verify, server);
    for (const path of ['/other-carrier', '/other-carrier/media', '/other-carrier?next=/media']) {
      const { status, socket } = await connect(path);
      expect(status).toBe(101);
      expect(await survives(socket)).toBe(true);
    }
    expect(verify).not.toHaveBeenCalled();
    expect((await connect()).status).toBe(401);
  });

  it('shows how to test a call', async () => {
    const media = new MediaCallRegistry();
    const seen: string[] = [];
    media.on('call', (call) => {
      for (const event of ['audio', 'dtmf', 'interrupted', 'resumed', 'ended'] as const) call.on(event, () => seen.push(event));
    });
    await runSample('new FakeMedia', { [`${name}/testing`]: { FakeMedia } }, { media, alaw: Buffer.alloc(160) });
    expect(seen).toEqual(['audio', 'dtmf', 'interrupted', 'resumed', 'ended']);
  });

  it.runIf(hasFastify)('does the same as routes of Fastify, next to another carrier', async () => {
    // Not by a literal, which would have to be there for the type check.
    const load = async (id: string) => ((await import(id)) as { default: unknown }).default;
    const app = ((await load('fastify')) as () => FastifyLike)();
    closers.push(() => app.close());
    const media = new MediaCallRegistry();
    const verify = vi.fn<Verify>(async () => ({ ok: true }));
    await runSample(
      "import websocket from '@fastify/websocket'",
      { '@fastify/websocket': await load('@fastify/websocket'), [name]: { verifyRequest: verify } },
      { ...names, app, media },
    );
    app.get('/other-carrier', { websocket: true }, echo);
    await app.listen({ port: 0, host: '127.0.0.1' });

    const other = await open(app.server, '/other-carrier');
    const accepted = await open(app.server, '/media?call=1');
    expect(accepted.status).toBe(101);
    expect(accepted.socket.protocol).toBe(MEDIA_SUBPROTOCOL);
    expect(verify).toHaveBeenCalledWith(expect.objectContaining({ method: 'GET', url: 'wss://bot.example.com/media?call=1' }));
    accepted.socket.send(JSON.stringify(startFrame()));
    await vi.waitFor(() => expect(media.size).toBe(1));

    verify.mockResolvedValueOnce({ ok: false, httpStatus: 401 });
    expect((await open(app.server, '/media')).status).toBe(401);
    verify.mockRejectedValueOnce(new Error('nonce store down'));
    expect((await open(app.server, '/media')).status).toBe(500);
    media.close();
    expect((await open(app.server, '/media')).status).toBe(503);
    expect(await survives(other.socket)).toBe(true);
  });
});

describe('the loop for synthesised speech', () => {
  beforeEach(() => void vi.useFakeTimers());
  afterEach(() => {
    expect(vi.getTimerCount()).toBe(0);
    vi.useRealTimers();
  });

  interface Loop {
    say(text: string): Promise<boolean>;
    bargeIn(): void;
  }
  /** A synthesiser that delivers `chunks` as fast as they are taken, and the loop on a call. */
  async function start(chunks: Buffer[]) {
    const registry = new MediaCallRegistry({ idleTimeoutMs: 60_000 }); // The fake edge sends no pings.
    let call!: MediaCall;
    registry.on('call', (c) => (call = c));
    const connect = (frame = startFrame()): EdgePlayout => {
      const edge = new EdgePlayout();
      registry.accept(edge.socket);
      edge.socket.receive(frame);
      return edge;
    };
    const edge = connect();
    const synthesise = async function* () {
      yield* chunks;
    };
    const loop = await runSample<Loop>('async function speak', {}, { call, synthesise }, '{ say, bargeIn }');
    return { ...loop, edge, call, connect };
  }

  it.each([20, 250, 2_000, 10_000])('plays all of it in order, delivered in chunks of %i ms', async (ms) => {
    const speech = Buffer.from(Array.from({ length: 10_000 * 8 + 3 }, (_, i) => i % 251));
    const chunks = Array.from({ length: Math.ceil(speech.length / (ms * 8)) }, (_, i) => speech.subarray(i * ms * 8, (i + 1) * ms * 8));
    const t = await start(chunks);
    const said = t.say('a long answer');
    await vi.advanceTimersByTimeAsync(8_400);
    expect(t.call.stats.audioBytesSent).toBeLessThan(speech.length); // It is paced.
    await vi.advanceTimersByTimeAsync(3_000);
    expect(await said).toBe(true);
    expect(Buffer.concat(t.edge.socket.of('media').map((f) => Buffer.from(f.payload as string, 'base64'))).equals(speech)).toBe(true);
    expect(t.edge.dropped).toBe(0);
    expect(t.edge.played).toBe(501);
    expect(t.edge.maxQueue).toBeLessThanOrEqual(76);
    t.edge.socket.receive(stopFrame(2));
    t.edge.stop();
  });

  it('stops for a barge-in, and speaks again after it', async () => {
    const t = await start([Buffer.alloc(80_000)]);
    const said = t.say('a long answer');
    await vi.advanceTimersByTimeAsync(3_000);
    t.bargeIn();
    const sent = t.edge.socket.sent.length;
    expect(t.edge.socket.frames.at(-1)).toEqual({ event: 'clear' });
    expect(t.call.queuedMs).toBe(0);
    await vi.advanceTimersByTimeAsync(3_000);
    expect(await said).toBe(false);
    expect(t.edge.socket.sent).toHaveLength(sent);
    void t.say('another one');
    const last = t.say('and at once a third');
    await vi.advanceTimersByTimeAsync(10_000);
    expect(await last).toBe(true);
    expect(t.edge.dropped).toBe(0);
    t.edge.socket.receive(stopFrame(2));
    t.edge.stop();
  });

  it('does not go on in mid-sentence on the next socket', async () => {
    const t = await start([Buffer.alloc(80_000)]);
    const said = t.say('a long answer');
    await vi.advanceTimersByTimeAsync(3_000);
    t.edge.stop();
    const next = t.connect(resumedFrame(2));
    await vi.advanceTimersByTimeAsync(3_000);
    expect(await said).toBe(false);
    expect(next.socket.sent).toEqual([]);
    next.socket.receive(stopFrame(2));
    next.stop();
  });
});

interface FastifyLike {
  server: nodeHttp.Server;
  get(path: string, options: { websocket: true }, handler: (socket: ws.WebSocket) => unknown): unknown;
  listen(options: { port: number; host: string }): Promise<unknown>;
  close(): Promise<unknown>;
}
