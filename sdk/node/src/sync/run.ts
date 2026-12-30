import { GossipApiError, GossipConnectionError, GossipError } from '../errors.js';
import type { PushedTrunk } from './compare.js';
import type { SyncErrorPhase, SyncReport, SyncResult } from './types.js';

/** One request for work, or several merged into one. */
export interface Work {
  /** `false`: only look whether the boot id is still the one that was pushed to. */
  full: boolean;
  retryRejected: boolean;
  force: boolean;
  /** The safety check is due. */
  check: boolean;
  /** The application asked for it, so something has probably changed. */
  asked: boolean;
  waiters: ((report: SyncReport) => void)[];
}

export interface Failure {
  digest: string;
  permanent: boolean;
  attempts: number;
  /** On the monotonic clock. */
  nextAt: number;
  /** Refused because the consumer has as many as it may have; deleting another one helps. */
  overLimit: boolean;
}

/** Everything that is only true for one process of the edge. */
export class Epoch {
  readonly trunks = new Map<string, PushedTrunk>();
  readonly failures = new Map<string, Failure>();
  readonly items = new Map<string, SyncResult>();
  /** Digests of the numbers this process pushed, to notice when somebody else changes them. */
  readonly dids = new Map<string, string>();
  /**
   * At how many safety checks in a row an item was no longer as this process had pushed it. `open`
   * until it is again: a repair that takes several tries is no second change.
   */
  readonly disturbed = new Map<string, { times: number; open: boolean }>();
  complete = false;

  constructor(readonly bootId: string) {}
}

/** One run. */
export class Run {
  /** Ends reads: on stop, and when the edge process is gone. */
  readonly reads = new AbortController();
  /**
   * Ends writes: only when the edge process is gone. A PUT given up while the edge works on it
   * could land after the PUT of the next run and undo it.
   */
  readonly writes = new AbortController();
  epoch: Epoch | undefined;
  bootChanged = false;
  stopped = false;
  /** A failure that makes trying the other items pointless. */
  failure: RunFailure | undefined;
  lostInARow = 0;
  pushed = 0;
  deleted = 0;
  /** What was no longer as this process had pushed it. */
  readonly disturbed: Disturbance[] = [];
  /** How many warnings of each sort this run has logged. */
  readonly warned = new Map<string, number>();
}

export interface Disturbance {
  kind: 'trunk' | 'did';
  id: string;
  times: number;
}

export class RunFailure extends Error {
  constructor(
    readonly outcome: Exclude<SyncReport['outcome'], 'complete'>,
    readonly phase: SyncErrorPhase,
    readonly error: unknown,
    readonly retryAfterMs?: number,
  ) {
    super(outcome);
  }
}

export class BootChanged extends Error {}

export function itemKey(kind: 'trunk' | 'did', id: string): string {
  return `${kind}:${id}`;
}

export function emptyWork(): Work {
  return { full: false, retryRejected: false, force: false, check: false, asked: false, waiters: [] };
}

export function merge(into: Work, from: Work): Work {
  into.full ||= from.full;
  into.retryRejected ||= from.retryRejected;
  into.force ||= from.force;
  into.check ||= from.check;
  into.asked ||= from.asked;
  into.waiters.push(...from.waiters);
  return into;
}

/** 50 to 100 % of a wait, so that replicas that failed together do not come back together. */
export function jitter(ms: number): number {
  return ms * (0.5 + Math.random() * 0.5);
}

export function isUnknown(error: unknown): boolean {
  return error instanceof GossipError && error.outcome === 'unknown';
}

/** A 401, or the 429 the edge answers after too many of them. */
export function isAboutTheToken(error: unknown): error is GossipApiError {
  return error instanceof GossipApiError && (error.status === 401 || error.details['reason'] === 'auth_failures');
}

export function asRunFailure(error: unknown): RunFailure {
  if (error instanceof RunFailure) return error;
  if (isAboutTheToken(error)) return new RunFailure('unauthorized', 'auth', error, error.retryAfterMs);
  if (error instanceof GossipConnectionError) return new RunFailure('unreachable', 'edge', error);
  if (error instanceof GossipError) return new RunFailure('edge_error', 'edge', error, error.retryAfterMs);
  return new RunFailure('internal_error', 'internal', error);
}
