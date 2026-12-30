import { type AddressInfo, createServer } from 'node:net';
import { expect } from 'vitest';
import { GossipClient, type GossipClientOptions, GossipError, type LogFields, type Logger, type TrunkConfig } from '../src/index.js';
import type { FakeEdge } from '../src/testing/index.js';

export { fixture, readApi } from './media/support.js';

export const BASE_URL = 'http://edge.example.com:8080';

export function clientFor(edge: FakeEdge, options: Partial<GossipClientOptions> = {}): GossipClient {
  return new GossipClient({ baseUrl: BASE_URL, token: edge.token, fetch: edge.fetch, ...options });
}

/** A trunk with digest auth; every call returns a new object. */
export function trunk(overrides: Partial<TrunkConfig> = {}): TrunkConfig {
  return {
    host: 'sip.carrier.example.com',
    transport: 'udp',
    auth: { mode: 'digest', username: 'acct-1', password: 'pw-one-secret' },
    number_format: 'e164_plus',
    caller_id_header: 'from',
    max_channels: 10,
    cps: 5,
    ...overrides,
  };
}

/** Numbers of the documentation style the repository's fixtures use. */
export const number = (n: number): string => `+9180555${String(n).padStart(5, '0')}`;

export interface LogLine {
  level: string;
  fields: LogFields;
  message: string;
}

export function recordingLogger(): Logger & { lines: LogLine[] } {
  const lines: LogLine[] = [];
  const at = (level: string) => (fields: LogFields, message: string) => void lines.push({ level, fields, message });
  return { lines, debug: at('debug'), info: at('info'), warn: at('warn'), error: at('error') };
}

export async function freePort(): Promise<number> {
  const server = createServer().listen(0, '127.0.0.1');
  await new Promise((resolve) => server.once('listening', resolve));
  const { port } = server.address() as AddressInfo;
  await new Promise((resolve) => server.close(resolve));
  return port;
}

/** The error a promise rejects with. */
export async function failure<E extends GossipError = GossipError>(work: Promise<unknown>): Promise<E> {
  try {
    await work;
  } catch (error) {
    expect(error).toBeInstanceOf(GossipError);
    return error as E;
  }
  throw new Error('did not reject');
}
