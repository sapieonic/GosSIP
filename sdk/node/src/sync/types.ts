import type { GossipClient } from '../client.js';
import type { Logger } from '../logger.js';
import type { Health } from '../types.js';
import type { TrunkSourceData } from './desired.js';

/**
 * Reads what the edge should have. Called for every run, sometimes twice, and must read the
 * database each time: a cached answer lets this replica undo a newer edit. Throwing is safe and
 * changes nothing on the edge; returning an incomplete list is not.
 */
export type TrunkSource = (context: { signal: AbortSignal }) => Promise<TrunkSourceData>;

export interface SyncLock {
  /**
   * Resolves to a release function, or to `null` when another replica holds the lock: the sync then
   * asks again every second or two. After a minute of `null` it goes on without the lock and tells
   * `onError`, as it does when this rejects or takes more than 10 s. Releasing may take 5 s.
   */
  acquire(signal: AbortSignal): Promise<(() => Promise<void> | void) | null>;
}

export interface TrunkSyncOptions {
  client: GossipClient;
  /**
   * Your consumer id, as in the callbacks. The edge knows the consumer from the token alone, and the
   * sync deletes what its source does not have: with the token of another deployment it would delete
   * live trunks there. So nothing is written once the edge names another consumer than this.
   */
  consumer: string;
  source: TrunkSource;
  /**
   * Lets one replica at a time push. Optional: replicas agree without it. It saves duplicate
   * work and does not make anything correct, because a lock with a lifetime can run out while its
   * holder is paused, and the edge has no way to refuse the late holder.
   */
  lock?: SyncLock;
  /** Safety check. Default 5 minutes, at least 1 s; each wait is 75 to 100 % of it, so replicas spread out. */
  checkIntervalMs?: number;
  /** First wait after a failure. Default 1 s, doubling up to `retryMaxMs`. */
  retryBaseMs?: number;
  /** Default 30 s. */
  retryMaxMs?: number;
  /** Wait after a 401. Default 60 s: only a new token helps, and the edge throttles wrong ones. */
  authRetryMs?: number;
  /**
   * Requests at the same time, 1 to 100. Default 16. The edge closes connections above
   * `GOSSIP_HTTP_MAX_CONNS_PER_IP` (default 256) for one address, and replicas behind one NAT share it:
   * keep replicas × `concurrency`, plus your dials, well below.
   */
  concurrency?: number;
  /** Longest time the source may take. Default 30 s. */
  sourceTimeoutMs?: number;
  /** Delete trunks and numbers of this consumer that the source does not have. Default `true`. */
  deleteUnknown?: boolean;
  /**
   * An empty list while the edge has some is more often a broken query than a wish. By default
   * nothing of that kind is deleted then, and `onError` is told. `true` takes it literally. This
   * goes for trunks and for numbers, each on its own; numbers still go together with their trunk.
   */
  allowEmpty?: boolean;
  /** Boot id the application stored before it restarted, so that `onBootChange` covers that gap too. */
  lastBootId?: string;
  logger?: Logger;
  /** An item was pushed, deleted or refused, or its state changed. Not called for "still the same". */
  onResult?: (result: SyncResult) => void;
  /** After every health answer: trunk states, drain state, boot id. */
  onHealth?: (health: Health) => void;
  /** The edge restarted. Every call of the old boot id is over. */
  onBootChange?: (oldBootId: string, newBootId: string) => void;
  onError?: (error: unknown, context: { phase: SyncErrorPhase }) => void;
}

export type SyncErrorPhase =
  | 'edge'
  | 'auth'
  /** The source threw, hung, or did not return lists. */
  | 'source'
  | 'empty_source'
  /** The source returned entries that cannot be used. What they may be about is not deleted. */
  | 'invalid_source'
  /** The token belongs to another consumer than `consumer`. Nothing is written. */
  | 'consumer'
  /** What this process pushed was changed or deleted again and again by somebody else. */
  | 'conflict'
  | 'lock'
  | 'internal';

export type SyncItemStatus =
  /** The edge has it as the source wants it. */
  | 'synced'
  | 'deleted'
  /** The edge refused it. Tried again when the data changes, the edge restarts, or the safety check runs. */
  | 'rejected'
  /** Did not work this time. Tried again soon. */
  | 'failed'
  /** Waits for another item: a number for its trunk, or a trunk to be deleted for its numbers. */
  | 'blocked';

export interface SyncResult {
  kind: 'trunk' | 'did';
  /** Trunk id, or the full number: mask it before you log it. */
  id: string;
  status: SyncItemStatus;
  bootId: string;
  /** Error code of the edge or of the SDK, for example `invalid_trunk_host` or `trunk_not_in_source`. */
  code?: string | undefined;
  /** `details.field`, `details.problem` and `details.reason` of the edge's error. */
  field?: string | undefined;
  problem?: string | undefined;
  message?: string | undefined;
  retryAt?: Date | undefined;
}

export interface SyncReport {
  outcome:
    | 'complete'
    | 'unreachable'
    | 'edge_error'
    | 'unauthorized'
    | 'wrong_consumer'
    | 'source_error'
    | 'internal_error'
    | 'stopped';
  bootId: string | undefined;
  /** Trunks and numbers sent and accepted, and deleted, by this run. */
  pushed: number;
  deleted: number;
  /** Items that are not as the source wants them. */
  problems: number;
}

export interface SyncStatus {
  state: 'stopped' | 'starting' | 'synced' | 'degraded' | 'failing';
  bootId: string | undefined;
  /** Every item was tried under the current boot id at least once. */
  synced: boolean;
  draining: boolean;
  running: boolean;
  lastCompleteAt: Date | undefined;
  /** Outcome of the last run, and how many failed in a row. */
  lastOutcome: SyncReport['outcome'] | undefined;
  consecutiveFailures: number;
  nextRunAt: Date | undefined;
  /** The source returned no trunks, or no numbers, while the edge had some; those were not deleted. */
  emptySource: boolean;
  /** Somebody else keeps changing what this process pushed, as far as the last checks have seen. */
  contested: boolean;
  /** How many items are in which state now. A deleted one is no longer an item; `onResult` tells of it. */
  counts: Record<Exclude<SyncItemStatus, 'deleted'>, number>;
  /** The items that are not `synced`. */
  problems: SyncResult[];
}

export interface RequestSyncOptions {
  /** Try items again that the edge refused, although their data did not change. */
  retryRejected?: boolean;
  /**
   * Push every trunk again, changed or not. The edge then resolves the hosts again; a trunk whose
   * addresses changed is replaced and registers anew.
   */
  force?: boolean;
}
