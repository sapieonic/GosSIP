/** Data of one WebSocket message, in every form the `ws` package may deliver it. */
export type MediaSocketData = string | Buffer | ArrayBuffer | Uint8Array | readonly Buffer[];

/**
 * What the SDK needs of a WebSocket: the part of the `ws` package's server-side `WebSocket` it
 * uses. The SDK does not depend on `ws`; any object of this shape will do.
 */
export interface MediaSocket {
  readonly readyState: number;
  /** Bytes accepted by `send` that have not reached the operating system yet. */
  readonly bufferedAmount: number;
  on(event: 'message', listener: (data: MediaSocketData, isBinary?: boolean) => void): unknown;
  on(event: 'close', listener: (code?: number) => void): unknown;
  on(event: 'error', listener: (err: Error) => void): unknown;
  on(event: 'ping' | 'pong', listener: () => void): unknown;
  // eslint-disable-next-line @typescript-eslint/no-explicit-any -- `ws` types this the same way
  off?(event: string, listener: (...args: any[]) => void): unknown;
  send(data: string): void;
  ping(): void;
  close(code?: number, reason?: string): void;
  /** Drops the connection without a close handshake. `close` is used when it is missing. */
  terminate?(): void;
}

/** `readyState` values (RFC 6455 API). */
export const SOCKET_OPEN = 1;
export const SOCKET_CLOSED = 3;

/** Source of monotonic time in milliseconds. */
export interface MonotonicClock {
  now(): number;
}

export const systemClock: MonotonicClock = { now: () => performance.now() };

/** The size of a message in bytes, without copying it. */
export function messageSize(data: MediaSocketData): number {
  if (typeof data === 'string') return Buffer.byteLength(data);
  if (Array.isArray(data)) return (data as readonly Buffer[]).reduce((sum, part) => sum + part.length, 0);
  return (data as ArrayBuffer | Uint8Array).byteLength;
}

export function messageText(data: MediaSocketData): string {
  if (typeof data === 'string') return data;
  if (Array.isArray(data)) return Buffer.concat(data as readonly Buffer[]).toString('utf8');
  if (data instanceof ArrayBuffer) return Buffer.from(data).toString('utf8');
  const view = data as Uint8Array;
  return Buffer.from(view.buffer, view.byteOffset, view.byteLength).toString('utf8');
}
