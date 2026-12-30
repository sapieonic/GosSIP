import type { ParsedCallback } from '../callbacks.js';
import { errorName, type GossipClient } from '../client.js';
import { GossipError, GossipInputError } from '../errors.js';
import { BOOT_ID, CONSUMER_ID } from '../ids.js';
import { guarded, type Logger } from '../logger.js';
import { numberProblem, type NumberRange } from '../options.js';
import { maskNumber, redactText } from '../redact.js';
import { monotonicMs } from '../time.js';
import { type Desired, Digester, type InvalidItem, readDesired } from './desired.js';
import { Pass, type PassContext, wrongConsumer } from './pass.js';
import { asRunFailure, BootChanged, emptyWork, Epoch, itemKey, jitter, merge, Run, RunFailure, type Work } from './run.js';
import type {
  RequestSyncOptions,
  SyncErrorPhase,
  SyncReport,
  SyncResult,
  SyncStatus,
  TrunkSyncOptions,
} from './types.js';

const MAX_BOOT_RESTARTS = 5;
const MAX_PASSES = 5;
const LOCK_RETRY_MS = 2_000;
const LOCK_TIMEOUT_MS = 10_000;
const LOCK_RELEASE_TIMEOUT_MS = 5_000;
/** A lock that is taken for this long is taken by nobody: a run of another replica is far shorter. */
const LOCK_WAIT_MS = 60_000;
const UNKNOWN_TRUNK_GAP_MS = 10_000;
/**
 * Least time between the end of a run that the timer started and the next one it starts. No back-off
 * is this short, so it changes nothing by itself. It is there so that a mistake in the
 * book-keeping of failures costs one run a second and not as many as the edge can answer.
 */
const TIMER_GAP_MS = 1_000;
/** Warnings of one sort that a run may log; the summary at its end counts the rest. */
const WARNINGS = 5;

type NumericOption =
  | 'checkIntervalMs'
  | 'retryBaseMs'
  | 'retryMaxMs'
  | 'authRetryMs'
  | 'concurrency'
  | 'sourceTimeoutMs';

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
  #startedByTimer = false;
  /** The timer starts no run before this. */
  #timerNotBefore = 0;
  #checkAt = 0;
  #retryAt: number | undefined;
  #unknownTrunkAt: number | undefined;
  #lastUnknownTrunk = Number.NEGATIVE_INFINITY;

  /** Since when the lock has been refused without a break. */
  #lockedSince: number | undefined;
  #lockGivenUp = false;

  /** When somebody else was last found changing things again. */
  #contestedAt: number | undefined;
  #failures = 0;
  #lastOutcome: SyncReport['outcome'] | undefined;
  #lastCompleteAt: number | undefined;
  #draining = false;
  #empty = { trunk: false, did: false };
  /** The unusable entries that `onError` was told of, so that it hears of them once. */
  #invalid = '';

  constructor(options: TrunkSyncOptions) {
    const given = (name: NumericOption, otherwise: number, range?: NumberRange): number => {
      const value = options[name] ?? otherwise;
      const problem = numberProblem(value, range);
      if (problem) throw new GossipInputError('TrunkSync', name, problem);
      return value;
    };
    if (typeof options.consumer !== 'string' || !CONSUMER_ID.test(options.consumer)) {
      throw new GossipInputError('TrunkSync', 'consumer', 'must be your consumer id at the edge');
    }
    this.#o = {
      ...options,
      checkIntervalMs: given('checkIntervalMs', 300_000, { min: TIMER_GAP_MS }),
      retryBaseMs: given('retryBaseMs', 1_000),
      retryMaxMs: given('retryMaxMs', 30_000),
      authRetryMs: given('authRetryMs', 60_000),
      concurrency: given('concurrency', 16, { max: 100, integer: true }),
      sourceTimeoutMs: given('sourceTimeoutMs', 30_000),
      deleteUnknown: options.deleteUnknown ?? true,
      allowEmpty: options.allowEmpty ?? false,
    };
    this.#client = options.client;
    this.#log = guarded(options.logger);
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
    this.#lockedSince = undefined;
    this.#lockGivenUp = false;
    this.#failures = 0;
  }

  /**
   * Call it after every change of a trunk or a number, once the change is committed. The source is
   * read after this call, so the change is never missed; calls during a run lead to one more run.
   *
   * Resolves when a run that saw the change has ended, whatever became of it, and never rejects.
   * After `stop()` it resolves with `stopped`.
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
    const counts: SyncStatus['counts'] = { synced: 0, rejected: 0, failed: 0, blocked: 0 };
    for (const { status } of items) if (status !== 'deleted') counts[status]++;
    const problems = items.filter((i) => i.status !== 'synced');
    const synced = this.#epoch?.complete ?? false;
    const emptySource = this.#empty.trunk || this.#empty.did;
    // Everybody checks at least once per interval, so a fight that goes on shows again before this ends.
    const contested = this.#contestedAt !== undefined && monotonicMs() - this.#contestedAt < 2 * this.#o.checkIntervalMs;
    let state: SyncStatus['state'];
    if (!this.#started) state = 'stopped';
    else if (this.#failures > 0) state = 'failing';
    else if (!synced) state = 'starting';
    else state = problems.length > 0 || emptySource || contested ? 'degraded' : 'synced';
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
      nextRunAt: next === undefined ? undefined : new Date(Date.now() + next - monotonicMs()),
      emptySource,
      contested,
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
    const now = monotonicMs();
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
    this.#loop = this.#work().finally(() => {
      this.#loop = undefined;
      if (this.#startedByTimer) this.#timerNotBefore = monotonicMs() + TIMER_GAP_MS;
      this.#startedByTimer = false;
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
        this.#retryAt = monotonicMs() + jitter(LOCK_RETRY_MS);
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
    const onlyAPersonHelps = failure.outcome === 'unauthorized' || failure.outcome === 'wrong_consumer';
    const backOff =
      onlyAPersonHelps ? authRetryMs : Math.min(retryMaxMs, retryBaseMs * 2 ** Math.min(this.#failures - 1, 20));
    // The edge's own wish is a minimum, so the spread goes on top of it.
    const wish = failure.retryAfterMs === undefined ? 0 : failure.retryAfterMs + jitter(retryBaseMs);
    const wait = Math.max(jitter(backOff), wish);
    this.#retryAt = monotonicMs() + wait;
    const fields = {
      outcome: failure.outcome,
      ...describe(failure.error),
      failures: this.#failures,
      retry_in_ms: Math.round(wait),
    };
    if (failure.outcome === 'unauthorized') this.#log.error(fields, 'gossip: the edge refuses our token; nothing can be synced');
    else if (failure.outcome === 'wrong_consumer') this.#log.error(fields, `gossip: ${(failure.error as Error).message}`);
    else this.#log.warn(fields, 'gossip: sync failed');
    this.#error(failure.error, failure.phase);
    return this.#report(failure.outcome);
  }

  #nextCheck(): number {
    return monotonicMs() + this.#o.checkIntervalMs * (0.75 + Math.random() * 0.25);
  }

  #dueAt(): number {
    let due = this.#checkAt;
    if (this.#retryAt !== undefined) due = Math.min(due, this.#retryAt);
    if (this.#unknownTrunkAt !== undefined) due = Math.min(due, this.#unknownTrunkAt);
    for (const failure of this.#epoch?.failures.values() ?? []) {
      // While whole runs fail, their back-off decides.
      if (!failure.permanent && this.#retryAt === undefined) due = Math.min(due, failure.nextAt);
    }
    return Math.max(due, this.#timerNotBefore);
  }

  #schedule(): void {
    if (!this.#started || this.#loop) return;
    clearTimeout(this.#timer);
    this.#timer = setTimeout(
      () => {
        const now = monotonicMs();
        if (now < this.#dueAt()) return this.#schedule();
        const check = now >= this.#checkAt;
        if (check) this.#checkAt = this.#nextCheck();
        if (this.#unknownTrunkAt !== undefined && now >= this.#unknownTrunkAt) {
          this.#unknownTrunkAt = undefined;
          this.#lastUnknownTrunk = now;
        }
        const owed = this.#owed;
        const onlyHint = !check && owed !== undefined && !owed.full;
        this.#startedByTimer = true;
        this.#kick({ full: !onlyHint, retryRejected: check, force: false, waiters: [] });
      },
      // One timer cannot be set further ahead than this; it then simply looks again.
      Math.min(Math.max(0, this.#dueAt() - monotonicMs()), 2 ** 31 - 1),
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
    for (const { consumer, id } of health.trunks ?? []) {
      run.failure ??= wrongConsumer(this.#o.consumer, consumer, `it has the trunk ${id}`);
    }
    this.#throwIfOver(run);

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
      this.#reportDisturbed(run);
      await this.#release(release);
    }
    this.#throwIfOver(run);
    epoch.complete = true;
    this.#lastCompleteAt = Date.now();
    const report = this.#report('complete', run);
    const { pushed, deleted, problems } = report;
    if (pushed + deleted > 0 || run.warned.size > 0) {
      this.#log.info({ boot_id: epoch.bootId, pushed, deleted, problems }, 'gossip: sync complete');
    }
    return report;
  }

  /** Forgets everything about the previous process of the edge. */
  #enter(bootId: string): Epoch {
    if (this.#epoch?.bootId === bootId) return this.#epoch;
    const old = this.#epoch?.bootId ?? this.#lastBootId;
    this.#epoch = new Epoch(bootId);
    this.#lastBootId = bootId;
    this.#empty = { trunk: false, did: false };
    if (old !== undefined && old !== bootId) {
      this.#log.warn({ old_boot_id: old, boot_id: bootId }, 'gossip: new edge process; pushing trunks and numbers again');
      this.#hook(() => this.#o.onBootChange?.(old, bootId));
    }
    return this.#epoch;
  }

  /**
   * Waits for the lock. A lock that does not work must not keep trunks off the edge, so an error
   * or no answer means going on without it, and so does a lock that nobody ever gives back.
   */
  async #acquire(run: Run): Promise<(() => Promise<void> | void) | null> {
    const { lock } = this.#o;
    if (!lock) return () => {};
    const attempt = (async () => lock.acquire(run.reads.signal))();
    try {
      const release = await within(attempt, LOCK_TIMEOUT_MS, run.reads.signal);
      if (release !== null) {
        this.#lockedSince = undefined;
        this.#lockGivenUp = false;
        return release;
      }
      this.#lockedSince ??= monotonicMs();
      if (monotonicMs() - this.#lockedSince < LOCK_WAIT_MS) return null;
      if (!this.#lockGivenUp) {
        this.#lockGivenUp = true;
        const text = `the sync lock has been taken for ${LOCK_WAIT_MS / 1000} s; going on without it`;
        this.#log.error({}, `gossip: ${text}`);
        this.#error(new Error(text), 'lock');
      }
      return () => {};
    } catch (error) {
      // It may still be granted; nobody would give it back then.
      attempt.then((release) => release?.()).catch(() => {});
      this.#throwIfOver(run);
      this.#log.warn(describe(error), 'gossip: the sync lock does not work; going on without it');
      this.#error(error, 'lock');
      return () => {};
    }
  }

  /** Whatever becomes of the lock, the run is over and the next one must be able to start. */
  async #release(release: () => Promise<void> | void): Promise<void> {
    try {
      await within((async () => release())(), LOCK_RELEASE_TIMEOUT_MS);
    } catch (error) {
      this.#log.warn(describe(error), 'gossip: the sync lock was not given back');
      this.#error(error, 'lock');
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
    // Its own signal, so that a query nobody waits for any more can be cancelled.
    const given = new AbortController();
    const read = (async () => this.#o.source({ signal: given.signal }))();
    try {
      const data = await within(read, this.#o.sourceTimeoutMs, run.reads.signal);
      return readDesired(data, this.#digester);
    } catch (error) {
      given.abort();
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
      consumer: this.#o.consumer,
      run,
      epoch,
      concurrency: this.#o.concurrency,
      deleteUnknown: this.#o.deleteUnknown,
      allowEmpty: this.#o.allowEmpty,
      retryBaseMs: this.#o.retryBaseMs,
      over: () => run.bootChanged || run.stopped || run.failure !== undefined,
      result: (result, acted) => this.#result(run, epoch, result, acted),
      emptySource: (kinds) => this.#setEmptySource(kinds),
      invalidSource: (items) => this.#setInvalidSource(items),
    };
  }

  #setEmptySource(empty: { trunk: boolean; did: boolean }): void {
    for (const kind of ['trunk', 'did'] as const) {
      if (!empty[kind] || this.#empty[kind]) continue;
      const what = kind === 'trunk' ? 'trunks' : 'numbers';
      const text = `the source returned no ${what} while the edge has some; no ${what} are deleted without allowEmpty`;
      this.#log.error({ kind }, `gossip: ${text}`);
      this.#error(new Error(text), 'empty_source');
    }
    this.#empty = empty;
  }

  /**
   * Something else writes for our consumer: another deployment with the same token, or a person. Once
   * is repaired and logged. Again within an hour is a fight that no check can win.
   */
  #reportDisturbed(run: Run): void {
    const { disturbed } = run;
    const repeated = disturbed.some((d) => d.times > 1);
    if (disturbed.length === 0) return;
    const names = disturbed.slice(0, 5).map(({ kind, id }) => `${kind} ${shown(kind, id)}`).join(', ');
    const text = `somebody else changed or deleted ${disturbed.length} trunks or numbers that this process had pushed (${names})`;
    this.#log.warn({ items: disturbed.length, repeated }, `gossip: ${text}`);
    if (!repeated) return;
    this.#contestedAt = monotonicMs();
    this.#error(new Error(`${text}, and not for the first time: do two databases share the consumer?`), 'conflict');
  }

  #setInvalidSource(items: readonly InvalidItem[]): void {
    const names = items.map(({ kind, id, problem }) => `${kind} ${shown(kind, id)}: ${problem}`);
    const all = names.join(', ');
    if (all === this.#invalid) return;
    this.#invalid = all;
    if (items.length === 0) return;
    const some = names.slice(0, 5).join(', ') + (names.length > 5 ? ', ...' : '');
    const text = `the source returned ${items.length} entries that cannot be used, and nothing they may stand for is deleted (${some})`;
    this.#log.error({ entries: items.length }, `gossip: ${text}`);
    this.#error(new Error(text), 'invalid_source');
  }

  #result(run: Run, epoch: Epoch, result: SyncResult, acted: boolean): void {
    const key = itemKey(result.kind, result.id);
    const before = epoch.items.get(key);
    if (result.status === 'deleted') epoch.items.delete(key);
    else epoch.items.set(key, result);
    const same = before?.status === result.status && before.code === result.code && before.problem === result.problem;
    if (same && !acted) return;
    const fields = {
      kind: result.kind,
      id: shown(result.kind, result.id),
      status: result.status,
      code: result.code,
      field: result.field,
      problem: result.problem,
    };
    // A full push can be thousands of items. Its summary is one line; what was deleted is worth its own.
    if (result.status === 'synced') this.#log.debug(fields, 'gossip: synced');
    else if (result.status === 'deleted') this.#log.info(fields, 'gossip: deleted');
    else {
      const sort = `${result.status} ${result.code}`;
      const count = (run.warned.get(sort) ?? 0) + 1;
      run.warned.set(sort, count);
      this.#log[count <= WARNINGS ? 'warn' : 'debug'](fields, 'gossip: not synced');
    }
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

/** An id as it may appear in logs. `(entry 3)` is no number and stays readable. */
function shown(kind: 'trunk' | 'did', id: string): string {
  return kind === 'did' && !id.startsWith('(') ? maskNumber(id) : redactText(id);
}

/** For logs. The message of a foreign error can hold anything, a connection string for example. */
function describe(error: unknown): Record<string, unknown> {
  return error instanceof GossipError
    ? { code: error.code, operation: error.operation, request_id: error.requestId }
    : { error: errorName(error) };
}

function within<T>(work: Promise<T>, ms: number, signal?: AbortSignal): Promise<T> {
  let timer: NodeJS.Timeout | undefined;
  let abort = () => {};
  const over = new Promise<never>((_resolve, reject) => {
    abort = () => reject(new Error('aborted'));
    if (signal?.aborted) abort();
    signal?.addEventListener('abort', abort, { once: true });
    timer = setTimeout(() => reject(new Error(`no answer within ${ms} ms`)), ms);
    timer.unref?.();
  });
  return Promise.race([work, over]).finally(() => {
    clearTimeout(timer);
    signal?.removeEventListener('abort', abort);
  });
}
