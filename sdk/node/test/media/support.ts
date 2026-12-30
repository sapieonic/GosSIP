import { EventEmitter } from 'node:events';
import { readFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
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
