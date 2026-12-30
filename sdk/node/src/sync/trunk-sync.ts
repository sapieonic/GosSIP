import type { GossipClient } from '../client.js';
import { errorName, isNotFound } from '../client.js';
import { GossipApiError, GossipConnectionError, GossipError } from '../errors.js';
import { BOOT_ID } from '../ids.js';
import { type Logger, noopLogger } from '../logger.js';
import { maskNumber } from '../redact.js';
import type { ParsedCallback } from '../callbacks.js';
import type { Did, DidConfig, Health, Trunk, TrunkConfig } from '../types.js';
import { didDiffers, pushedTrunk, type PushedTrunk, trunkPutReason, type PutReason } from './compare.js';
import { type Desired, type DesiredItem, Digester, readDesired, type TrunkSourceData } from './desired.js';

/**
 * Reads what the edge should have. Called for every run, sometimes twice, and must read the
 * database each time: a cached answer lets this replica undo a newer edit. Throwing is safe and
 * changes nothing on the edge; returning an incomplete list is not.
 */
export type TrunkSource = (context: { signal: AbortSignal }) => Promise<TrunkSourceData>;

export interface SyncLock {
  /** Resolves to a release function, or to `null` when another replica holds the lock. */
  acquire(signal: AbortSignal): Promise<(() => Promise<void> | void) | null>;
}

export interface TrunkSyncOptions {
  client: GossipClient;
  source: TrunkSource;
  /**
   * Lets one replica at a time push. Optional: replicas agree without it. It saves duplicate
   * work and does not make anything correct, because a lock with a lifetime can run out while its
   * holder is paused, and the edge has no way to refuse the late holder.
   */
  lock?: SyncLock;
  /** Safety check. Default 5 minutes; each wait is 75 to 100 % of it, so replicas spread out. */
  checkIntervalMs?: number;
  /** First wait after a failure. Default 1 s, doubling up to `retryMaxMs`. */
  retryBaseMs?: number;
  /** Default 30 s. */
  retryMaxMs?: number;
  /** Wait after a 401. Default 60 s: only a new token helps, and the edge throttles wrong ones. */
  authRetryMs?: number;
  /** Requests at the same time. Default 4. */
  concurrency?: number;
  /** Longest time the source may take. Default 30 s. */
  sourceTimeoutMs?: number;
  /** Delete trunks and numbers of this consumer that the source does not have. Default `true`. */
  deleteUnknown?: boolean;
  /**
   * An empty list of trunks while the edge has some is more often a broken query than a wish.
   * By default nothing is deleted then, and `onError` is told. `true` takes it literally.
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

export type SyncErrorPhase = 'edge' | 'auth' | 'source' | 'empty_source' | 'lock' | 'internal';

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
  /** The source was empty while the edge had trunks, so nothing was deleted. */
  emptySource: boolean;
  counts: Record<SyncItemStatus, number>;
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

/** One request for work, or several merged into one. */
interface Work {
  /** `false`: only look whether the boot id is still the one that was pushed to. */
  full: boolean;
  retryRejected: boolean;
  force: boolean;
  waiters: ((report: SyncReport) => void)[];
}

interface Failure {
  digest: string;
  permanent: boolean;
  attempts: number;
  nextAt: number;
  /** Refused because the consumer has as many as it may have; deleting another one helps. */
  overLimit: boolean;
}

/** Everything that is only true for one process of the edge. */
class Epoch {
  readonly trunks = new Map<string, PushedTrunk>();
  readonly failures = new Map<string, Failure>();
  readonly items = new Map<string, SyncResult>();
  complete = false;

  constructor(readonly bootId: string) {}
}

/** One run. */
class Run {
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
}

class RunFailure extends Error {
  constructor(
    readonly outcome: Exclude<SyncReport['outcome'], 'complete'>,
    readonly phase: SyncErrorPhase,
    readonly error: unknown,
    readonly retryAfterMs?: number,
  ) {
    super(outcome);
  }
}

class BootChanged extends Error {}

const MAX_BOOT_RESTARTS = 5;
const MAX_PASSES = 5;
const LOST_IN_A_ROW = 3;
const ITEM_RETRY_MAX_MS = 60_000;
const LOCK_RETRY_MS = 2_000;
const LOCK_TIMEOUT_MS = 10_000;
const UNKNOWN_TRUNK_GAP_MS = 10_000;
/** `delete` is no digest, so a refused deletion is told apart from a refused push. */
const DELETE = 'delete';

/**
 * Keeps the trunks and numbers of one consumer on the edge equal to the application's database,
 * through restarts of either side. The edge keeps them in memory only.
 *
 * A run reads what the edge has, then what the source wants, and changes only the difference.
 * Runs start: at `start()`; on `requestSync()`, which the application calls after an edit; when the
 * edge announces a start or any answer shows a new boot id; when a dial finds a trunk missing; after
 * failures, with back-off; and every few minutes as a safety check.
 */
export class TrunkSync {
  readonly #o: Required<
    Pick<
      TrunkSyncOptions,
      | 'checkIntervalMs'
      | 'retryBaseMs'
      | 'retryMaxMs'
      | 'authRetryMs'
      | 'concurrency'
      | 'sourceTimeoutMs'
      | 'deleteUnknown'
      | 'allowEmpty'
    >
  > &
    TrunkSyncOptions;
  readonly #client: GossipClient;
  readonly #log: Logger;
  readonly #digester = new Digester();

  #started = false;
  #unsubscribe: (() => void) | undefined;
  #epoch: Epoch | undefined;
  #lastBootId: string | undefined;

  /** The loop that works requests off, while there are any. */
  #loop: Promise<void> | undefined;
  #run: Run | undefined;
  /** The work of the current run while it can still take more: until the source is read. */
  #open: Work | undefined;
  #next: Work | undefined;
  /** What a failed run still owes; done by the next one. */
  #owed: Work | undefined;

  #timer: NodeJS.Timeout | undefined;
  #checkAt = 0;
  #retryAt: number | undefined;
  #unknownTrunkAt: number | undefined;
  #lastUnknownTrunk = Number.NEGATIVE_INFINITY;

  #failures = 0;
  #lastOutcome: SyncReport['outcome'] | undefined;
  #lastCompleteAt: number | undefined;
  #draining = false;
  #emptySource = false;

  constructor(options: TrunkSyncOptions) {
    this.#o = {
      ...options,
      checkIntervalMs: options.checkIntervalMs ?? 300_000,
      retryBaseMs: options.retryBaseMs ?? 1_000,
      retryMaxMs: options.retryMaxMs ?? 30_000,
      authRetryMs: options.authRetryMs ?? 60_000,
      concurrency: Math.max(1, options.concurrency ?? 4),
      sourceTimeoutMs: options.sourceTimeoutMs ?? 30_000,
      deleteUnknown: options.deleteUnknown ?? true,
      allowEmpty: options.allowEmpty ?? false,
    };
    this.#client = options.client;
    this.#log = options.logger ?? noopLogger;
    this.#lastBootId = options.lastBootId;
  }

  /** Starts with a full push and keeps going until `stop()`. Never throws; watch `onError` and `status()`. */
  start(): void {
    if (this.#started) return;
    this.#started = true;
    this.#unsubscribe = this.#client.observe({
      onBootId: (id) => this.#observedBootId(id),
      onUnknownTrunk: () => this.#unknownTrunk(),
    });
    this.#checkAt = this.#nextCheck();
    this.#kick({ full: true, retryRejected: true, force: false, waiters: [] });
  }

  /**
   * Stops, and resolves when nothing is running any more. A run in progress finishes the requests it
   * has already sent and starts no new ones. `start()` may be called again.
   */
  async stop(): Promise<void> {
    if (this.#started) {
      this.#started = false;
      this.#unsubscribe?.();
      this.#unsubscribe = undefined;
      clearTimeout(this.#timer);
      this.#timer = undefined;
      if (this.#run) {
        this.#run.stopped = true;
        this.#run.reads.abort();
      }
      this.#resolve([this.#next, this.#open, this.#owed], this.#report('stopped'));
      this.#next = undefined;
      // A start() right after this must not join the run that is ending.
      this.#open = undefined;
    }
    await this.#loop;
    if (this.#started) return;
    this.#epoch = undefined;
    this.#owed = undefined;
    this.#retryAt = undefined;
    this.#unknownTrunkAt = undefined;
    this.#failures = 0;
  }

  /**
   * Call it after every change of a trunk or a number, once the change is committed. The source is
   * read after this call, so the change is never missed; calls during a run lead to one more run.
   *
   * Resolves when a run that saw the change has ended, whatever became of it, and never rejects.
   * After a failed run the sync goes on trying by itself.
   */
  requestSync(options: RequestSyncOptions = {}): Promise<SyncReport> {
    if (!this.#started) return Promise.resolve(this.#report('stopped'));
    return new Promise((resolve) => {
      this.#kick({
        full: true,
        retryRejected: options.retryRejected === true || options.force === true,
        force: options.force === true,
        waiters: [resolve],
      });
    });
  }

  /**
   * Pass every verified callback, or only `edge-started`. Returns whether it was an `edge-started`.
   * The message only makes the sync look: it asks `GET /v1/health` and believes that. So a
   * duplicate, a late one or one from a process that is gone does no harm.
   */
  handleCallback(event: ParsedCallback): boolean {
    if (event.event !== 'edge-started') return false;
    this.noteBootId(event.boot_id);
    return true;
  }

  /** A boot id seen elsewhere, for example by another client in the application. Only a hint, too. */
  noteBootId(bootId: string): void {
    if (!this.#started || !BOOT_ID.test(bootId)) return;
    const epoch = this.#run ? this.#run.epoch : this.#epoch;
    // A run that has not asked for the boot id yet will see it by itself.
    if (this.#run && !epoch) return;
    if (epoch?.bootId === bootId && (this.#run || epoch.complete)) return;
    // Not for the current run, which has its boot id already: the next one has to look.
    this.#kick(emptyWork(), false);
  }

  status(): SyncStatus {
    const items = [...(this.#epoch?.items.values() ?? [])];
    const counts: Record<SyncItemStatus, number> = { synced: 0, deleted: 0, rejected: 0, failed: 0, blocked: 0 };
    for (const item of items) counts[item.status]++;
    const problems = items.filter((i) => i.status !== 'synced');
    const synced = this.#epoch?.complete ?? false;
    let state: SyncStatus['state'];
    if (!this.#started) state = 'stopped';
    else if (this.#failures > 0) state = 'failing';
    else if (!synced) state = 'starting';
    else state = problems.length > 0 || this.#emptySource ? 'degraded' : 'synced';
    const next = this.#timer ? this.#dueAt() : undefined;
    return {
      state,
      bootId: this.#epoch?.bootId,
      synced,
      draining: this.#draining,
      running: this.#run !== undefined,
      lastCompleteAt: this.#lastCompleteAt === undefined ? undefined : new Date(this.#lastCompleteAt),
      lastOutcome: this.#lastOutcome,
      consecutiveFailures: this.#failures,
      nextRunAt: next === undefined ? undefined : new Date(next),
      emptySource: this.#emptySource,
      counts,
      problems,
    };
  }

  // --- When to run -------------------------------------------------------------------------------

  #observedBootId(bootId: string): void {
    const run = this.#run;
    if (!run) return this.noteBootId(bootId);
    if (run.epoch && run.epoch.bootId !== bootId) {
      // The rest of this run would push to a process that is not the one it looked at.
      run.bootChanged = true;
      run.reads.abort();
      run.writes.abort();
    }
  }

  /** The edge lost a trunk, or the application dialled one that is not in the source. */
  #unknownTrunk(): void {
    if (!this.#started) return;
    const now = Date.now();
    const at = this.#lastUnknownTrunk + UNKNOWN_TRUNK_GAP_MS;
    if (now < at) {
      // Every dial to a trunk nobody has would start a run otherwise.
      this.#unknownTrunkAt ??= at;
      this.#schedule();
      return;
    }
    this.#lastUnknownTrunk = now;
    this.#kick({ full: true, retryRejected: false, force: false, waiters: [] });
  }

  #kick(work: Work, mayJoin = true): void {
    if (this.#open && mayJoin) {
      merge(this.#open, work);
      return;
    }
    this.#next = this.#next ? merge(this.#next, work) : work;
    if (this.#loop) return;
    clearTimeout(this.#timer);
    this.#timer = undefined;
    this.#loop = this.#work()
      // Only a logger that throws gets here. The sync outlives it.
      .catch(() => {})
      .finally(() => {
        this.#loop = undefined;
        // A request can slip in between the last look at #next and this line.
        if (this.#next && this.#started) this.#kick(emptyWork());
        else this.#schedule();
      });
  }

  async #work(): Promise<void> {
    while (this.#started && this.#next) {
      const work = this.#owed ? merge(this.#next, this.#owed) : this.#next;
      this.#next = undefined;
      this.#owed = undefined;
      this.#open = work;
      const run = new Run();
      this.#run = run;
      let ended: SyncReport | 'locked';
      try {
        ended = await this.#attempt(work, run);
        if (ended !== 'locked') {
          this.#failures = 0;
          this.#retryAt = undefined;
        }
      } catch (error) {
        ended = this.#failed(work, error);
      } finally {
        this.#open = undefined;
        this.#run = undefined;
      }
      if (ended === 'locked') {
        // Nothing is done yet, so whoever waits goes on waiting.
        this.#owed = work;
        this.#retryAt = Date.now() + jitter(LOCK_RETRY_MS);
        continue;
      }
      this.#lastOutcome = ended.outcome;
      this.#resolve([work], ended);
    }
    if (!this.#started) this.#resolve([this.#next, this.#owed], this.#report('stopped'));
  }

  #failed(work: Work, error: unknown): SyncReport {
    const failure = error instanceof RunFailure ? error : new RunFailure('internal_error', 'internal', error);
    if (failure.outcome === 'stopped') return this.#report('stopped');
    this.#failures++;
    this.#owed = { ...work, waiters: [] };
    const { retryBaseMs, retryMaxMs, authRetryMs } = this.#o;
    const backOff =
      failure.outcome === 'unauthorized' ? authRetryMs : Math.min(retryMaxMs, retryBaseMs * 2 ** Math.min(this.#failures - 1, 20));
    // The edge's own wish is a minimum, so the spread goes on top of it.
    const wish = failure.retryAfterMs === undefined ? 0 : failure.retryAfterMs + jitter(retryBaseMs);
    this.#retryAt = Date.now() + Math.max(jitter(backOff), wish);
    const fields = {
      outcome: failure.outcome,
      ...describe(failure.error),
      failures: this.#failures,
      retry_in_ms: this.#retryAt - Date.now(),
    };
    if (failure.outcome === 'unauthorized') this.#log.error(fields, 'gossip: the edge refuses our token; nothing can be synced');
    else this.#log.warn(fields, 'gossip: sync failed');
    this.#error(failure.error, failure.phase);
    return this.#report(failure.outcome);
  }

  #nextCheck(): number {
    return Date.now() + this.#o.checkIntervalMs * (0.75 + Math.random() * 0.25);
  }

  #dueAt(): number {
    let due = this.#checkAt;
    if (this.#retryAt !== undefined) due = Math.min(due, this.#retryAt);
    if (this.#unknownTrunkAt !== undefined) due = Math.min(due, this.#unknownTrunkAt);
    for (const failure of this.#epoch?.failures.values() ?? []) {
      // While whole runs fail, their back-off decides.
      if (!failure.permanent && this.#retryAt === undefined) due = Math.min(due, failure.nextAt);
    }
    return due;
  }

  #schedule(): void {
    if (!this.#started || this.#loop) return;
    clearTimeout(this.#timer);
    this.#timer = setTimeout(
      () => {
        const now = Date.now();
        if (now < this.#dueAt()) return this.#schedule();
        const check = now >= this.#checkAt;
        if (check) this.#checkAt = this.#nextCheck();
        if (this.#unknownTrunkAt !== undefined && now >= this.#unknownTrunkAt) {
          this.#unknownTrunkAt = undefined;
          this.#lastUnknownTrunk = now;
        }
        const owed = this.#owed;
        const onlyHint = !check && owed !== undefined && !owed.full;
        this.#kick({ full: !onlyHint, retryRejected: check, force: false, waiters: [] });
      },
      // One timer cannot be set further ahead than this; it then simply looks again.
      Math.min(Math.max(0, this.#dueAt() - Date.now()), 2 ** 31 - 1),
    );
    this.#timer.unref?.();
  }

  #resolve(works: (Work | undefined)[], report: SyncReport): void {
    for (const work of works) {
      for (const waiter of work?.waiters.splice(0) ?? []) waiter(report);
    }
  }

  #report(outcome: SyncReport['outcome'], run?: Run): SyncReport {
    const items = [...(this.#epoch?.items.values() ?? [])];
    return {
      outcome,
      bootId: this.#epoch?.bootId,
      pushed: run?.pushed ?? 0,
      deleted: run?.deleted ?? 0,
      problems: items.filter((i) => i.status !== 'synced').length,
    };
  }

  // --- One run -----------------------------------------------------------------------------------

  async #attempt(work: Work, first: Run): Promise<SyncReport | 'locked'> {
    let run = first;
    for (let restarts = 0; ; restarts++) {
      try {
        return await this.#once(work, run);
      } catch (error) {
        if (run.stopped) throw new RunFailure('stopped', 'internal', error);
        if (!run.bootChanged) throw asRunFailure(error);
        if (restarts >= MAX_BOOT_RESTARTS) throw new RunFailure('edge_error', 'edge', new BootChanged('the edge keeps restarting'));
        this.#log.info({}, 'gossip: the edge restarted during a sync; starting over');
        // What was pushed went to a process that is gone, so a hint is no longer enough.
        work.full = true;
        run = new Run();
        this.#run = run;
      }
    }
  }

  async #once(work: Work, run: Run): Promise<SyncReport | 'locked'> {
    const health = await this.#client.health({ signal: run.reads.signal });
    const seen = this.#client.bootId;
    if (seen !== undefined && seen !== health.boot_id) {
      // Another request met a newer process while this answer was on its way.
      run.bootChanged = true;
      throw new BootChanged();
    }
    const epoch = this.#enter(health.boot_id);
    run.epoch = epoch;
    this.#draining = health.draining;
    this.#hook(() => this.#o.onHealth?.(health));

    if (!work.full && epoch.complete) {
      this.#open = undefined;
      return this.#report('complete', run);
    }
    work.full = true;

    const release = await this.#acquire(run);
    if (release === null) return 'locked';
    try {
      await this.#converge(work, run, epoch);
    } finally {
      try {
        await release();
      } catch (error) {
        this.#error(error, 'lock');
      }
    }
    this.#throwIfOver(run);
    epoch.complete = true;
    this.#lastCompleteAt = Date.now();
    return this.#report('complete', run);
  }

  /** Forgets everything about the previous process of the edge. */
  #enter(bootId: string): Epoch {
    if (this.#epoch?.bootId === bootId) return this.#epoch;
    const old = this.#epoch?.bootId ?? this.#lastBootId;
    this.#epoch = new Epoch(bootId);
    this.#lastBootId = bootId;
    this.#emptySource = false;
    if (old !== undefined && old !== bootId) {
      this.#log.warn({ old_boot_id: old, boot_id: bootId }, 'gossip: new edge process; pushing trunks and numbers again');
      this.#hook(() => this.#o.onBootChange?.(old, bootId));
    }
    return this.#epoch;
  }

  /**
   * Waits for the lock. A lock that does not work must not keep trunks off the edge, so an error
   * or no answer means going on without it.
   */
  async #acquire(run: Run): Promise<(() => Promise<void> | void) | null> {
    const { lock } = this.#o;
    if (!lock) return () => {};
    const attempt = (async () => lock.acquire(run.reads.signal))();
    try {
      return await within(attempt, LOCK_TIMEOUT_MS, run.reads.signal);
    } catch (error) {
      // It may still be granted; nobody would give it back then.
      attempt.then((release) => release?.()).catch(() => {});
      this.#throwIfOver(run);
      this.#log.warn(describe(error), 'gossip: the sync lock does not work; going on without it');
      this.#error(error, 'lock');
      return () => {};
    }
  }

  /**
   * Repeats until the source did not change while its data was being written. Two replicas can
   * otherwise leave an old value behind: this one reads, somebody edits and another replica pushes
   * the edit, then this one pushes what it had read. An edit is committed before it is pushed, so
   * reading the source once more after writing finds every such case.
   */
  async #converge(work: Work, run: Run, epoch: Epoch): Promise<void> {
    for (let pass = 1; ; pass++) {
      // The edge first, the source second. Whatever is on the edge was committed before it was
      // pushed, so if the source does not have it now, it was deleted, not just added.
      const [trunks, dids] = await Promise.all([
        this.#client.trunks.listAll({ signal: run.reads.signal }),
        this.#client.dids.listAll({ signal: run.reads.signal }),
      ]);
      this.#throwIfOver(run);
      this.#open = undefined;
      const desired = await this.#read(run);
      // Trying again what was refused, or pushing everything, is for the first pass only.
      const { retryRejected, force } = pass === 1 ? work : emptyWork();
      const context = this.#passContext(run, epoch);
      const writes = await new Pass(context, { retryRejected, force }, desired, trunks, dids).run();
      this.#throwIfOver(run);
      if (writes === 0) return;
      const after = await this.#read(run);
      if (after.digest === desired.digest) return;
      if (pass >= MAX_PASSES) {
        throw new RunFailure('source_error', 'source', new Error('the source gives a different answer on every read'));
      }
      this.#log.info({}, 'gossip: the source changed during the sync; going over it again');
    }
  }

  async #read(run: Run): Promise<Desired> {
    const read = (async () => this.#o.source({ signal: run.reads.signal }))();
    let data: TrunkSourceData;
    try {
      data = await within(read, this.#o.sourceTimeoutMs, run.reads.signal);
      return readDesired(data, this.#digester);
    } catch (error) {
      this.#throwIfOver(run);
      throw new RunFailure('source_error', 'source', error);
    }
  }

  #throwIfOver(run: Run): void {
    if (run.bootChanged) throw new BootChanged();
    if (run.stopped) throw new RunFailure('stopped', 'internal', undefined);
    if (run.failure) throw run.failure;
  }

  #passContext(run: Run, epoch: Epoch): PassContext {
    return {
      client: this.#client,
      run,
      epoch,
      concurrency: this.#o.concurrency,
      deleteUnknown: this.#o.deleteUnknown,
      allowEmpty: this.#o.allowEmpty,
      retryBaseMs: this.#o.retryBaseMs,
      over: () => run.bootChanged || run.stopped || run.failure !== undefined,
      result: (result, acted) => this.#result(epoch, result, acted),
      emptySource: (empty) => this.#setEmptySource(empty),
    };
  }

  #setEmptySource(empty: boolean): void {
    if (empty && !this.#emptySource) {
      const text = 'the source returned no trunks while the edge has some; nothing is deleted without allowEmpty';
      this.#log.error({}, `gossip: ${text}`);
      this.#error(new Error(text), 'empty_source');
    }
    this.#emptySource = empty;
  }

  #result(epoch: Epoch, result: SyncResult, acted: boolean): void {
    const key = itemKey(result.kind, result.id);
    const before = epoch.items.get(key);
    if (result.status === 'deleted') epoch.items.delete(key);
    else epoch.items.set(key, result);
    const same = before?.status === result.status && before.code === result.code && before.problem === result.problem;
    if (same && !acted) return;
    const fields = {
      kind: result.kind,
      id: result.kind === 'did' ? maskNumber(result.id) : result.id,
      status: result.status,
      code: result.code,
      field: result.field,
      problem: result.problem,
    };
    if (result.status === 'synced' || result.status === 'deleted') this.#log.info(fields, 'gossip: synced');
    else this.#log.warn(fields, 'gossip: not synced');
    this.#hook(() => this.#o.onResult?.(result));
  }

  #error(error: unknown, phase: SyncErrorPhase): void {
    this.#hook(() => this.#o.onError?.(error, { phase }));
  }

  /** Runs application code that must not break the sync, whether it throws or rejects. */
  #hook(call: () => unknown): void {
    const failed = (error: unknown) => this.#log.error({ error: errorName(error) }, 'gossip: a sync hook failed');
    try {
      const result = call();
      if (result instanceof Promise) result.catch(failed);
    } catch (error) {
      failed(error);
    }
  }
}

// --- One pass over the items ----------------------------------------------------------------------

interface PassContext {
  client: GossipClient;
  run: Run;
  epoch: Epoch;
  concurrency: number;
  deleteUnknown: boolean;
  allowEmpty: boolean;
  retryBaseMs: number;
  /** No further request may start. */
  over: () => boolean;
  result: (result: SyncResult, acted: boolean) => void;
  emptySource: (empty: boolean) => void;
}

/** Brings the edge from what it has to what the source wants, item by item. */
class Pass {
  readonly #c: PassContext;
  readonly #work: Pick<Work, 'retryRejected' | 'force'>;
  readonly #desired: Desired;
  /** What the edge has, kept up to date during the pass. */
  readonly #edgeTrunks: Map<string, Trunk>;
  readonly #edgeDids: Map<string, Did>;
  #writes = 0;

  constructor(context: PassContext, work: Pick<Work, 'retryRejected' | 'force'>, desired: Desired, trunks: Trunk[], dids: Did[]) {
    this.#c = context;
    this.#work = work;
    this.#desired = desired;
    this.#edgeTrunks = new Map(trunks.map((t) => [t.id, t]));
    this.#edgeDids = new Map(dids.map((d) => [d.number, d]));
  }

  /** Resolves to the number of changes that were made, or may have been. */
  async run(): Promise<number> {
    const { trunks, invalid, unidentified } = this.#desired;
    const held = (kind: 'trunk' | 'did') => new Set(invalid.filter((i) => i.kind === kind).map((i) => i.id));
    const heldTrunks = held('trunk');
    const heldDids = held('did');

    const nothingWanted = trunks.size === 0 && !invalid.some((i) => i.kind === 'trunk');
    const empty =
      nothingWanted && !this.#c.allowEmpty && this.#c.deleteUnknown && this.#edgeTrunks.size + this.#edgeDids.size > 0;
    this.#c.emptySource(empty);
    const mayDelete = this.#c.deleteUnknown && !empty && !unidentified.trunk;
    const mayDeleteDids = mayDelete && !unidentified.did;

    this.#forgetGone(heldTrunks, heldDids);
    for (const { kind, id, problem } of invalid) {
      this.#report(kind, id, 'rejected', false, { code: problem });
    }

    // A number whose trunk the source does not have (any more) cannot work, and would keep that
    // trunk from being deleted.
    const wantedDids = new Map<string, DesiredItem<DidConfig>>();
    for (const [number, item] of this.#desired.dids ?? []) {
      const trunkId = item.config.trunk_id;
      const known = trunks.has(trunkId) || heldTrunks.has(trunkId);
      if (known || (!mayDeleteDids && this.#edgeTrunks.has(trunkId))) wantedDids.set(number, item);
      else this.#report('did', number, 'rejected', false, { code: 'trunk_not_in_source' });
    }

    // Numbers go before the trunks they use, trunks come before the numbers that need them.
    if (mayDeleteDids && this.#desired.dids) {
      const gone = [...this.#edgeDids.keys()].filter((n) => !wantedDids.has(n) && !heldDids.has(n));
      await this.#each(gone, (number) => this.#deleteDid(number));
    }
    const refused = await this.#putTrunks([...trunks]);
    await this.#putDids([...wantedDids]);
    if (mayDelete) {
      const gone = [...this.#edgeTrunks.keys()].filter((id) => !trunks.has(id) && !heldTrunks.has(id));
      const before = this.#edgeTrunks.size;
      await this.#each(gone, (id) => this.#deleteTrunk(id));
      if (refused.length > 0 && this.#edgeTrunks.size < before) {
        // The limit was full with trunks that are gone now.
        const again = new Set(refused.map(([id]) => id));
        for (const id of again) this.#c.epoch.failures.delete(itemKey('trunk', id));
        await this.#putTrunks(refused);
        await this.#putDids([...wantedDids].filter(([, item]) => again.has(item.config.trunk_id)));
      }
    }
    return this.#writes;
  }

  /** Items that are neither wanted nor on the edge leave the books. */
  #forgetGone(heldTrunks: Set<string>, heldDids: Set<string>): void {
    const { epoch } = this.#c;
    const { trunks, dids, invalid } = this.#desired;
    const invalidKeys = new Set(invalid.map((i) => itemKey(i.kind, i.id)));
    const relevant = (key: string): boolean => {
      if (invalidKeys.has(key)) return true;
      const id = key.slice(key.indexOf(':') + 1);
      return key.startsWith('trunk:')
        ? trunks.has(id) || heldTrunks.has(id) || this.#edgeTrunks.has(id)
        : (dids?.has(id) ?? false) || heldDids.has(id) || (dids !== undefined && this.#edgeDids.has(id));
    };
    for (const key of [...epoch.items.keys()]) if (!relevant(key)) epoch.items.delete(key);
    for (const key of [...epoch.failures.keys()]) if (!relevant(key)) epoch.failures.delete(key);
    for (const id of [...epoch.trunks.keys()]) if (!this.#edgeTrunks.has(id)) epoch.trunks.delete(id);
  }

  /** Resolves to the trunks that were refused because a limit is full. */
  async #putTrunks(items: [string, DesiredItem<TrunkConfig>][]): Promise<[string, DesiredItem<TrunkConfig>][]> {
    const { epoch, client, run } = this.#c;
    const overLimit: [string, DesiredItem<TrunkConfig>][] = [];
    await this.#each(items, async ([id, item]) => {
      const onEdge = this.#edgeTrunks.get(id);
      const pushed = epoch.trunks.get(id);
      const reason: PutReason | undefined = this.#work.force
        ? 'forced'
        : trunkPutReason(item.config, item.digest, onEdge, pushed);
      if (reason === undefined) {
        // Somebody replaced it for a reason that is not ours to mend (its addresses changed).
        if (pushed && onEdge) epoch.trunks.set(id, pushedTrunk(item.config, item.digest, onEdge, pushed.unstableDns));
        this.#done('trunk', id, false);
        return;
      }
      if (this.#isHeld('trunk', id, item.digest)) {
        if (epoch.failures.get(itemKey('trunk', id))?.overLimit) overLimit.push([id, item]);
        return;
      }
      const error = await this.#write(async () => {
        const { value } = await client.trunks.put(id, item.config, { signal: run.writes.signal });
        // Same settings and a new `updated_at`: if the addresses moved as well, this PUT was a needless
        // replacement caused by the name server, and the next one would be too.
        const movedByDns =
          reason === 'replaced_elsewhere' &&
          value.updated_at !== onEdge?.updated_at &&
          value.resolved_addresses.join(',') !== onEdge?.resolved_addresses.join(',');
        epoch.trunks.set(id, pushedTrunk(item.config, item.digest, value, (pushed?.unstableDns ?? false) || movedByDns));
        this.#edgeTrunks.set(id, value);
      });
      if (error === undefined) {
        run.pushed++;
        this.#done('trunk', id, true);
        return;
      }
      // The answer was lost, so what the edge has now is not known.
      if (isUnknown(error)) epoch.trunks.delete(id);
      if (isOverLimit(error)) overLimit.push([id, item]);
      this.#failed('trunk', id, item.digest, error);
    });
    return overLimit;
  }

  async #putDids(items: [string, DesiredItem<DidConfig>][]): Promise<void> {
    const { client, run } = this.#c;
    await this.#each(items, async ([number, item]) => {
      if (!didDiffers(item.config, this.#edgeDids.get(number))) {
        this.#done('did', number, false);
        return;
      }
      if (!this.#edgeTrunks.has(item.config.trunk_id)) {
        this.#report('did', number, 'blocked', false, { code: 'trunk_not_on_edge' });
        return;
      }
      if (this.#isHeld('did', number, item.digest)) return;
      const error = await this.#write(async () => {
        const { value } = await client.dids.put(number, item.config, { signal: run.writes.signal });
        this.#edgeDids.set(number, value);
      });
      if (error !== undefined) return this.#failed('did', number, item.digest, error);
      run.pushed++;
      this.#done('did', number, true);
    });
  }

  async #deleteDid(number: string): Promise<void> {
    if (this.#isHeld('did', number, DELETE)) return;
    const { client, run, epoch } = this.#c;
    const error = await this.#write(() => client.dids.delete(number, { signal: run.writes.signal }));
    if (error !== undefined && !isNotFound(error, 'did')) return this.#failed('did', number, DELETE, error);
    this.#edgeDids.delete(number);
    // There is room again for a number that was refused because the limit was full.
    for (const [key, failure] of epoch.failures) {
      if (failure.overLimit && key.startsWith('did:')) epoch.failures.delete(key);
    }
    this.#deleted('did', number, this.#desired.dids?.has(number) === true);
  }

  async #deleteTrunk(id: string): Promise<void> {
    const numbers = [...this.#edgeDids.values()].filter((d) => d.trunk_id === id).length;
    if (numbers > 0) {
      this.#report('trunk', id, 'blocked', false, { code: 'conflict', message: `${numbers} numbers still use it` });
      return;
    }
    if (this.#isHeld('trunk', id, DELETE)) return;
    const { client, run, epoch } = this.#c;
    const error = await this.#write(() => client.trunks.delete(id, { signal: run.writes.signal }));
    if (error !== undefined && !isNotFound(error, 'trunk')) return this.#failed('trunk', id, DELETE, error);
    this.#edgeTrunks.delete(id);
    epoch.trunks.delete(id);
    this.#deleted('trunk', id, false);
  }

  /** Runs `task` for every item, a few at a time, until something makes going on pointless. */
  async #each<T>(items: T[], task: (item: T) => Promise<void>): Promise<void> {
    const queue = items[Symbol.iterator]();
    const worker = async () => {
      for (let next = queue.next(); !next.done && !this.#c.over(); next = queue.next()) await task(next.value);
    };
    await Promise.all(Array.from({ length: Math.min(this.#c.concurrency, items.length) }, worker));
  }

  /** Sends one change. Resolves to its error, after noting what the error says about the whole run. */
  async #write(send: () => Promise<unknown>): Promise<unknown> {
    const { run } = this.#c;
    try {
      await send();
      this.#writes++;
      run.lostInARow = 0;
      return undefined;
    } catch (error) {
      if (isUnknown(error)) this.#writes++;
      if (error instanceof GossipConnectionError) {
        // One time-out can be one slow name server; several in a row are the edge or the network.
        if (++run.lostInARow >= LOST_IN_A_ROW || error.outcome === 'not_sent') run.failure ??= asRunFailure(error);
      } else {
        run.lostInARow = 0;
        const throttled =
          error instanceof GossipApiError && (error.status === 429 || (error.status === 503 && error.retryAfterMs !== undefined));
        if (throttled || (error instanceof GossipApiError && error.status === 401)) run.failure ??= asRunFailure(error);
      }
      return error ?? new Error('unknown error');
    }
  }

  /** An earlier failure of the same change that is not due again. */
  #isHeld(kind: 'trunk' | 'did', id: string, digest: string): boolean {
    const failure = this.#c.epoch.failures.get(itemKey(kind, id));
    if (!failure || failure.digest !== digest || this.#work.retryRejected || this.#work.force) return false;
    return failure.permanent || Date.now() < failure.nextAt;
  }

  #failed(kind: 'trunk' | 'did', id: string, digest: string, error: unknown): void {
    // The process is gone or the run was called off: this says nothing about the item.
    if (this.#c.run.bootChanged) return;
    const { failures } = this.#c.epoch;
    const key = itemKey(kind, id);
    const before = failures.get(key);
    const attempts = before?.digest === digest ? before.attempts + 1 : 1;
    const permanent = isPermanent(error);
    const asked = error instanceof GossipError ? (error.retryAfterMs ?? 0) : 0;
    const wait = jitter(Math.min(ITEM_RETRY_MAX_MS, this.#c.retryBaseMs * 2 ** Math.min(attempts, 20)));
    const nextAt = Date.now() + Math.max(wait, asked);
    failures.set(key, { digest, permanent, attempts, nextAt, overLimit: isOverLimit(error) });
    this.#report(kind, id, permanent ? 'rejected' : 'failed', true, {
      ...problemOf(error),
      ...(permanent ? {} : { retryAt: new Date(nextAt) }),
    });
  }

  #done(kind: 'trunk' | 'did', id: string, acted: boolean): void {
    this.#c.epoch.failures.delete(itemKey(kind, id));
    this.#report(kind, id, 'synced', acted, {});
  }

  /** `refused`: the source has the item but it cannot be on the edge; that is its state, not `deleted`. */
  #deleted(kind: 'trunk' | 'did', id: string, refused: boolean): void {
    this.#c.run.deleted++;
    this.#c.epoch.failures.delete(itemKey(kind, id));
    if (!refused) this.#report(kind, id, 'deleted', true, {});
  }

  #report(
    kind: 'trunk' | 'did',
    id: string,
    status: SyncItemStatus,
    acted: boolean,
    extra: Partial<Omit<SyncResult, 'kind' | 'id' | 'status' | 'bootId'>>,
  ): void {
    this.#c.result({ kind, id, status, bootId: this.#c.epoch.bootId, ...extra }, acted);
  }
}

// --- Helpers --------------------------------------------------------------------------------------

function itemKey(kind: 'trunk' | 'did', id: string): string {
  return `${kind}:${id}`;
}

function emptyWork(): Work {
  return { full: false, retryRejected: false, force: false, waiters: [] };
}

function merge(into: Work, from: Work): Work {
  into.full ||= from.full;
  into.retryRejected ||= from.retryRejected;
  into.force ||= from.force;
  into.waiters.push(...from.waiters);
  return into;
}

/** 50 to 100 % of a wait, so that replicas that failed together do not come back together. */
function jitter(ms: number): number {
  return ms * (0.5 + Math.random() * 0.5);
}

function isUnknown(error: unknown): boolean {
  return error instanceof GossipError && error.outcome === 'unknown';
}

/** Whether trying the same again can only give the same answer. */
function isPermanent(error: unknown): boolean {
  if (!(error instanceof GossipError) || error.retryable) return false;
  // 401 is about our token, and a 404 for a number means its trunk vanished just now.
  if (error instanceof GossipApiError) return error.code !== 'unauthorized' && error.code !== 'not_found';
  return error.code === 'invalid_input';
}

function isOverLimit(error: unknown): boolean {
  return error instanceof GossipApiError && error.details['problem'] === 'limit_reached';
}

function asRunFailure(error: unknown): RunFailure {
  if (error instanceof RunFailure) return error;
  if (error instanceof GossipApiError && error.status === 401) return new RunFailure('unauthorized', 'auth', error);
  if (error instanceof GossipConnectionError) return new RunFailure('unreachable', 'edge', error);
  if (error instanceof GossipError) return new RunFailure('edge_error', 'edge', error, error.retryAfterMs);
  return new RunFailure('internal_error', 'internal', error);
}

function problemOf(error: unknown): Pick<SyncResult, 'code' | 'field' | 'problem' | 'message'> {
  if (!(error instanceof GossipError)) return { code: 'internal_error' };
  const details: Readonly<Record<string, unknown>> = error instanceof GossipApiError ? error.details : {};
  const text = (name: string) => (typeof details[name] === 'string' ? (details[name] as string) : undefined);
  return { code: error.code, field: text('field'), problem: text('problem') ?? text('reason'), message: error.message };
}

/** For logs. The message of a foreign error can hold anything, a connection string for example. */
function describe(error: unknown): Record<string, unknown> {
  return error instanceof GossipError
    ? { code: error.code, operation: error.operation, request_id: error.requestId }
    : { error: errorName(error) };
}

function within<T>(work: Promise<T>, ms: number, signal: AbortSignal): Promise<T> {
  return new Promise<T>((resolve, reject) => {
    const abort = () => reject(new Error('aborted'));
    if (signal.aborted) abort();
    const timer = setTimeout(() => reject(new Error(`no answer within ${ms} ms`)), ms);
    timer.unref?.();
    signal.addEventListener('abort', abort, { once: true });
    work.then(resolve, reject).finally(() => {
      clearTimeout(timer);
      signal.removeEventListener('abort', abort);
    });
  });
}
