import { EventEmitter, once } from 'node:events';
import { readFileSync } from 'node:fs';
import * as nodeHttp from 'node:http';
import type { AddressInfo } from 'node:net';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import ts from 'typescript';
import { afterEach, describe, expect, it, vi } from 'vitest';
import * as ws from 'ws';
import { MEDIA_SUBPROTOCOL, MediaCallRegistry } from '../../src/media/index.js';
import { startFrame, stopFrame } from './support.js';

// The set-up code of docs/media.md is what people copy, so it is what runs here.
const root = join(dirname(fileURLToPath(import.meta.url)), '../..');
const { name } = JSON.parse(readFileSync(join(root, 'package.json'), 'utf8')) as { name: string };
const blocks = [...readFileSync(join(root, 'docs/media.md'), 'utf8').matchAll(/^```ts\n(.*?)^```$/gms)].map((m) => m[1]!);
const sample = blocks.find((b) => b.includes("server.on('upgrade'")) ?? '';

type Verify = (input: Record<string, unknown>) => Promise<unknown>;
const servers: nodeHttp.Server[] = [];
afterEach(() => {
  for (const server of servers.splice(0)) {
    server.closeAllConnections();
    server.close();
  }
});

async function run(verify: Verify) {
  const server = nodeHttp.createServer();
  servers.push(server);
  let media: MediaCallRegistry | undefined;
  class Registry extends MediaCallRegistry {
    constructor(options: object) {
      super(options);
      media = this;
    }
  }
  const modules: Record<string, unknown> = {
    'node:http': nodeHttp,
    ws,
    [name]: { MEDIA_SUBPROTOCOL, MediaCallRegistry: Registry, verifyRequest: verify },
  };
  const { outputText } = ts.transpileModule(sample, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
  });
  const scope = {
    require: (id: string) => modules[id],
    exports: {},
    server,
    logger: undefined,
    consumer: 'agency',
    secrets: ['a secret'],
    nonceStore: {},
  };
  new Function(...Object.keys(scope), outputText)(...Object.values(scope));
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  const url = `ws://127.0.0.1:${(server.address() as AddressInfo).port}/media?call=1`;
  /** The status of the answer to an upgrade, and the socket if it was 101. */
  const connect = async (): Promise<{ status: number; socket: ws.WebSocket }> => {
    const socket = new ws.WebSocket(url, MEDIA_SUBPROTOCOL);
    socket.on('error', () => undefined);
    const status = await new Promise<number>((resolve) => {
      socket.once('open', () => resolve(101));
      socket.once('unexpected-response', (_req, res) => {
        resolve(res.statusCode ?? 0);
        res.destroy();
      });
    });
    return { status, socket };
  };
  return { media: media!, connect };
}

describe('the code in docs/media.md', () => {
  it('is valid TypeScript', () => {
    expect(blocks.length).toBeGreaterThanOrEqual(3);
    for (const block of blocks) {
      const { diagnostics } = ts.transpileModule(block, { reportDiagnostics: true });
      expect(diagnostics?.map((d) => d.messageText)).toEqual([]);
    }
  });

  // The other tests here put a stand-in for verifyRequest under the sample. This one holds every
  // block against the declarations of the SDK, ws and Node.js.
  it('fits the real types', () => {
    const file = join(root, 'test/media/docs-media-md.ts');
    const names = blocks.map((_, i) => `sample${i}`);
    const source = `
      import type { Server } from 'node:http';
      import type { Logger, MediaCall, MediaCallRegistry as Registry, NonceStore, HangupCallback } from '${name}';
      ${blocks[0]}
      declare const server: Server, logger: Logger, consumer: string, secrets: string[], nonceStore: NonceStore;
      declare const event: HangupCallback, alaw: Buffer;
      declare const recogniser: { write(audio: Buffer): void }, menu: { press(digit: string): void };
      declare const prompts: { finished(name: string, cleared: boolean): void };
      declare const bot: { pause(): void; repeatLastPrompt(): void; dispose(): void };
      ${blocks
        .slice(1)
        .map((block, i) => `export async function ${names[i + 1]}(media: Registry, call: MediaCall) {\n${block}\n}`)
        .join('\n')}`;
    const { config } = ts.readConfigFile(join(root, 'tsconfig.json'), ts.sys.readFile) as { config: object };
    const { options } = ts.parseJsonConfigFileContent(config, ts.sys, root);
    // Fragments: nothing reads their results.
    const compilerOptions = { ...options, noUnusedLocals: false, noUnusedParameters: false };
    const host = ts.createCompilerHost(compilerOptions);
    const { getSourceFile, fileExists } = host;
    host.fileExists = (path) => path === file || fileExists(path);
    host.getSourceFile = (path, language, ...rest) =>
      path === file ? ts.createSourceFile(path, source, language) : getSourceFile(path, language, ...rest);
    const program = ts.createProgram([file], compilerOptions, host);
    const problems = ts.getPreEmitDiagnostics(program, program.getSourceFile(file)!);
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
});
