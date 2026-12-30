import { afterEach, vi } from 'vitest';
import {
  type DidConfig,
  type GossipClientOptions,
  type SyncReport,
  type SyncResult,
  type TrunkConfig,
  type TrunkSourceData,
  TrunkSync,
  type TrunkSyncOptions,
} from '../../src/index.js';
import { FakeEdge, type FakeEdgeOptions } from '../../src/testing/index.js';
import { clientFor, recordingLogger } from '../support.js';

export const MINUTE = 60_000;
export const CHECK = 5 * MINUTE;

/** The application's tables. Reading them gives copies, as a query would. */
export class Database {
  readonly trunks = new Map<string, TrunkConfig>();
  readonly dids = new Map<string, DidConfig>();
  reads = 0;

  read(): Required<TrunkSourceData> {
    this.reads++;
    return structuredClone({
      trunks: [...this.trunks].map(([id, config]) => ({ id, config })),
      dids: [...this.dids].map(([number, config]) => ({ number, config })),
    });
  }
}

const running: TrunkSync[] = [];

/** One replica of the application. */
export class Replica {
  readonly results: SyncResult[] = [];
  readonly errors: { phase: string; error: unknown }[] = [];
  readonly boots: [string, string][] = [];
  readonly logger = recordingLogger();
  readonly sync: TrunkSync;
  readonly client;

  constructor(edge: FakeEdge, db: Database, options: Partial<TrunkSyncOptions> = {}, client: Partial<GossipClientOptions> = {}) {
    this.client = clientFor(edge, { logger: this.logger, ...client });
    this.sync = new TrunkSync({
      client: this.client,
      consumer: edge.consumer,
      source: async () => db.read(),
      logger: this.logger,
      onResult: (r) => this.results.push(r),
      onError: (error, { phase }) => this.errors.push({ phase, error }),
      onBootChange: (a, b) => this.boots.push([a, b]),
      ...options,
    });
    running.push(this.sync);
  }

  /** The last word on every item, as `trunk:main synced`. */
  get outcomes(): string[] {
    const last = new Map(this.results.map((r) => [`${r.kind}:${r.id}`, r]));
    return [...last].map(([key, r]) => `${key} ${r.status}${r.code ? ` ${r.code}` : ''}`).sort();
  }
}

export function setUp(options: Partial<TrunkSyncOptions> = {}, edgeOptions: FakeEdgeOptions = {}) {
  const edge = new FakeEdge({ deliver: () => 204, ...edgeOptions });
  const db = new Database();
  const replica = new Replica(edge, db, options);
  return { edge, db, replica, sync: replica.sync };
}

/** Lets everything run that needs no waiting. */
export const settle = (): Promise<unknown> => vi.advanceTimersByTimeAsync(0);
export const pass = (ms: number): Promise<unknown> => vi.advanceTimersByTimeAsync(ms);

/** Waits for a report while fake time goes on. */
export async function reported(work: Promise<SyncReport>, ms = 0): Promise<SyncReport> {
  let report: SyncReport | undefined;
  void work.then((r) => (report = r));
  await pass(ms);
  if (!report) throw new Error('the run has not ended');
  return report;
}

export function gate(): { wait: Promise<void>; open: () => void } {
  let open = () => {};
  const wait = new Promise<void>((resolve) => (open = resolve));
  return { wait, open };
}

/** Small seeded generator (mulberry32), so that a failing case can be run again. */
export function random(seed: number): () => number {
  let s = seed;
  return () => {
    s = (s + 0x6d2b79f5) | 0;
    let t = Math.imul(s ^ (s >>> 15), 1 | s);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

afterEach(async () => {
  for (const sync of running.splice(0)) {
    const stopped = sync.stop();
    if (vi.isFakeTimers()) await vi.advanceTimersByTimeAsync(2 * MINUTE);
    await stopped;
  }
  vi.useRealTimers();
});
