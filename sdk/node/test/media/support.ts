import { EventEmitter } from 'node:events';
import { readFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import ts from 'typescript';
import type { MediaSocket } from '../../src/media/socket.js';

const api = join(dirname(fileURLToPath(import.meta.url)), '../../../../api');

export const readApi = (path: string): string => readFileSync(join(api, path), 'utf8');
export const fixture = (name: string): Record<string, unknown> =>
  JSON.parse(readApi(`fixtures/${name}.json`)) as Record<string, unknown>;

/**
 * Behaves like a server-side `ws` WebSocket. It is a real EventEmitter on purpose: an 'error' event
 * without a listener throws, as it would in production.
 */
export class FakeSocket extends EventEmitter implements MediaSocket {
  readyState = 1;
  bufferedAmount = 0;
  sent: string[] = [];
  pings = 0;
  closedWith: { code?: number | undefined; reason?: string | undefined } | undefined;
  terminated = false;
  /** Whether the peer completes the close handshake. */
  answersClose = true;

  send(data: string): void {
    if (this.readyState !== 1) throw new Error('not open');
    this.sent.push(data);
  }
  ping(): void {
    this.pings++;
  }
  close(code?: number, reason?: string): void {
    if (this.readyState >= 2) return;
    this.readyState = 2;
    this.closedWith = { code, reason };
    if (this.answersClose) queueMicrotask(() => this.drop(code ?? 1005));
  }
  terminate(): void {
    this.terminated = true;
    queueMicrotask(() => this.drop(1006));
  }

  // The far side.
  receive(frame: unknown): void {
    this.emit('message', Buffer.from(typeof frame === 'string' ? frame : JSON.stringify(frame)), false);
  }
  drop(code = 1006): void {
    if (this.readyState === 3) return;
    this.readyState = 3;
    this.emit('close', code, Buffer.alloc(0));
  }
  get frames(): Array<Record<string, unknown>> {
    return this.sent.map((s) => JSON.parse(s) as Record<string, unknown>);
  }
  of(event: string): Array<Record<string, unknown>> {
    return this.frames.filter((f) => f.event === event);
  }
  get audioBytes(): number {
    return this.of('media').reduce((n, f) => n + Buffer.from(f.payload as string, 'base64').length, 0);
  }
}

export const CALL_A = 'call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7';
export const CALL_B = 'call_01KBZ3W9ZZ8Y7X6W5V4T3S2R1Q';
export const streamId = (n: number): string => `str_01KBZ3VB1C2D3E4F5G6H7J8K${String(n).padStart(2, '0')}`;

export function startFrame(over: Record<string, unknown> = {}): Record<string, unknown> {
  return { ...fixture('ws-start'), stream_id: streamId(1), ...over };
}
export function resumedFrame(n: number, over: Record<string, unknown> = {}): Record<string, unknown> {
  return startFrame({
    stream_id: streamId(n),
    timestamp: n * 1000,
    resumed: true,
    previous_stream_id: streamId(n - 1),
    ...over,
  });
}
export const audioFrame = (sequence: number, timestamp = 0, fill = 0xd5): Record<string, unknown> => ({
  event: 'media',
  sequence,
  timestamp,
  payload: Buffer.alloc(160, fill).toString('base64'),
});
export const markEcho = (
  sequence: number,
  name: string,
  cleared = false,
  timestamp = 100,
): Record<string, unknown> => ({
  event: 'mark',
  sequence,
  timestamp,
  name,
  cleared,
});
export const stopFrame = (sequence: number, reason = 'remote_hangup'): Record<string, unknown> => ({
  event: 'stop',
  sequence,
  timestamp: 100,
  reason,
});

/**
 * Plays out what the session sends the way the edge does (internal/media/playout.go): a queue of
 * 100 frames that loses its oldest when full, one frame every 20 ms, marks echoed once reached.
 */
export class EdgePlayout {
  readonly socket = new FakeSocket();
  /** Messages are held back while this is set, as in a network stall. */
  stalled = false;
  played = 0;
  dropped = 0;
  silenceWhileBusy = 0;
  maxQueue = 0;
  #queue = 0;
  #partial = 0;
  #pushed = 0;
  #popped = 0;
  #read = 0;
  #marks: Array<{ name: string; after: number }> = [];
  #sequence = 1;
  readonly #timer = setInterval(() => this.#tick(), 20);

  /** Frames in the queue now. */
  get queued(): number {
    this.#take();
    return this.#queue;
  }

  #take(): void {
    if (this.stalled) return;
    for (const f of this.socket.frames.slice(this.#read)) {
      this.#read++;
      if (f.event === 'media') {
        this.#partial += Buffer.from(f.payload as string, 'base64').length;
        for (; this.#partial >= 160; this.#partial -= 160) this.#push();
      } else if (f.event === 'mark') {
        this.#pad();
        this.#marks.push({ name: f.name as string, after: this.#pushed });
      }
      else {
        this.#popped += this.#queue;
        this.#queue = 0;
        this.#partial = 0;
        this.#echo(this.#marks.splice(0), true);
      }
      this.maxQueue = Math.max(this.maxQueue, this.#queue);
    }
  }
  #push(): void {
    if (this.#queue === 100) {
      this.dropped++;
      this.#popped++;
    } else this.#queue++;
    this.#pushed++;
  }
  /** An unfinished frame is filled with silence before a mark, or when nothing else is left to play. */
  #pad(): void {
    if (this.#partial > 0) this.#push();
    this.#partial = 0;
  }
  #tick(): void {
    this.#take();
    if (this.#queue === 0) this.#pad();
    if (this.#queue > 0) {
      this.#queue--;
      this.#popped++;
      this.played++;
    } else if (this.#marks.length > 0 || this.played > 0) this.silenceWhileBusy++;
    const reached = this.#marks.filter((m) => m.after <= this.#popped);
    this.#marks = this.#marks.slice(reached.length);
    this.#echo(reached, false);
  }
  #echo(marks: Array<{ name: string }>, cleared: boolean): void {
    for (const m of marks) this.socket.receive(markEcho(++this.#sequence, m.name, cleared));
  }
  stop(): void {
    clearInterval(this.#timer);
    this.socket.drop(1000);
  }
}

/** A small deterministic generator, so that a failure can be repeated from its seed. */
export function random(seed: number): () => number {
  let a = seed;
  return () => {
    a = (a + 0x6d2b79f5) | 0;
    let t = Math.imul(a ^ (a >>> 15), 1 | a);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

const root = join(dirname(fileURLToPath(import.meta.url)), '../..');
/** The code blocks of docs/media.md. People copy them, so the tests run them. */
export const docsBlocks = [...readFileSync(join(root, 'docs/media.md'), 'utf8').matchAll(/^```ts\n(.*?)^```$/gms)].map((m) => m[1]!);

/**
 * Runs the one block of docs/media.md that contains `marker`, and returns the value of `result` in it.
 * `scope` has the names the block uses without declaring them, `modules` what it imports.
 */
export async function runSample<T>(
  marker: string,
  modules: Record<string, unknown>,
  scope: Record<string, unknown>,
  result = 'undefined',
): Promise<T> {
  const [sample, ...others] = docsBlocks.filter((block) => block.includes(marker));
  if (!sample || others.length > 0) throw new Error(`not in exactly one block: ${marker}`);
  const { outputText } = ts.transpileModule(sample, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022, esModuleInterop: true },
  });
  const names = { require: (id: string) => modules[id], exports: {}, ...scope };
  const AsyncFunction = (async () => {}).constructor as new (...args: string[]) => (...args: unknown[]) => Promise<T>;
  return new AsyncFunction(...Object.keys(names), `${outputText}\nreturn ${result};`)(...Object.values(names));
}
