import { type GossipClient, isNotFound } from '../client.js';
import { GossipApiError, GossipConnectionError, GossipError } from '../errors.js';
import { maskNumber } from '../redact.js';
import { monotonicMs } from '../time.js';
import type { Did, DidConfig, Trunk, TrunkConfig } from '../types.js';
import { didDiffers, pushedTrunk, type PutReason, trunkPutReason } from './compare.js';
import type { Desired, DesiredItem, InvalidItem } from './desired.js';
import { asRunFailure, type Epoch, isAboutTheToken, isUnknown, itemKey, jitter, type Run, RunFailure, type Work } from './run.js';
import type { SyncItemStatus, SyncResult } from './types.js';

const LOST_IN_A_ROW = 3;
const ITEM_RETRY_MAX_MS = 60_000;
/** `delete` is no digest, so a refused deletion is told apart from a refused push. */
const DELETE = 'delete';

export interface PassContext {
  client: GossipClient;
  consumer: string;
  run: Run;
  epoch: Epoch;
  concurrency: number;
  deleteUnknown: boolean;
  allowEmpty: boolean;
  retryBaseMs: number;
  /** No further request may start. */
  over: () => boolean;
  result: (result: SyncResult, acted: boolean) => void;
  /** For which kinds the source returned nothing although the edge has some. */
  emptySource: (kinds: { trunk: boolean; did: boolean }) => void;
  /** Entries of the source that cannot be used; called on every pass, also with none. */
  invalidSource: (items: readonly InvalidItem[]) => void;
}

export type PassWork = Pick<Work, 'retryRejected' | 'force' | 'check' | 'asked'>;

/** Brings the edge from what it has to what the source wants, item by item. */
export class Pass {
  readonly #c: PassContext;
  readonly #work: PassWork;
  /** Items that were not as this process had pushed them, or still are not. */
  readonly #stillDisturbed = new Set<string>();
  readonly #desired: Desired;
  /** What the edge has, kept up to date during the pass. */
  readonly #edgeTrunks: Map<string, Trunk>;
  readonly #edgeDids: Map<string, Did>;
  #writes = 0;
  /** Keys of the failures that this pass met again or made: only those are worth another try. */
  readonly #stillFailing = new Set<string>();

  constructor(context: PassContext, work: PassWork, desired: Desired, trunks: Trunk[], dids: Did[]) {
    this.#c = context;
    this.#work = work;
    this.#desired = desired;
    this.#edgeTrunks = new Map(trunks.map((t) => [t.id, t]));
    this.#edgeDids = new Map(dids.map((d) => [d.number, d]));
  }

  /** Resolves to the number of changes that were made, or may have been. */
  async run(): Promise<number> {
    for (const [kind, items] of [['trunk', this.#edgeTrunks], ['did', this.#edgeDids]] as const) {
      for (const [id, { consumer }] of items) this.#checkConsumer(consumer, `it has the ${kind} ${kind === 'did' ? maskNumber(id) : id}`);
    }
    if (!this.#c.over()) await this.#converge();
    // Every item was looked at, so a failure that did not come up belongs to a change nobody wants to
    // make now: its item is fine, or waits for another one. It must go, whatever the reason: its
    // time would come, nothing would be tried, and the next run would start at once, for ever.
    if (!this.#c.over()) {
      const { failures } = this.#c.epoch;
      for (const key of failures.keys()) if (!this.#stillFailing.has(key)) failures.delete(key);
      if (this.#work.check) {
        const { disturbed } = this.#c.epoch;
        for (const key of disturbed.keys()) if (!this.#stillDisturbed.has(key)) disturbed.delete(key);
      }
    }
    return this.#writes;
  }

  /**
   * The health answer names the consumer before a pass starts, but an older edge does not, and the
   * token may have been changed since.
   */
  #checkConsumer(consumer: string, how: string): void {
    this.#c.run.failure ??= wrongConsumer(this.#c.consumer, consumer, how);
  }

  async #converge(): Promise<void> {
    const { trunks, invalid, unidentified } = this.#desired;
    const held = (kind: 'trunk' | 'did') => new Set(invalid.filter((i) => i.kind === kind).map((i) => i.id));
    const heldTrunks = held('trunk');
    const heldDids = held('did');

    // Nothing at all is more often a broken query than a wish. Numbers on a trunk that is to go are
    // not proof of one: they could not stay in any case.
    const guarded = this.#c.deleteUnknown && !this.#c.allowEmpty;
    const stays = (trunkId: string) => trunks.has(trunkId) || heldTrunks.has(trunkId);
    const { dids } = this.#desired;
    const empty = {
      trunk: guarded && trunks.size + heldTrunks.size === 0 && !unidentified.trunk && this.#edgeTrunks.size + this.#edgeDids.size > 0,
      did:
        guarded &&
        dids !== undefined &&
        dids.size + heldDids.size === 0 &&
        !unidentified.did &&
        [...this.#edgeDids.values()].some((d) => stays(d.trunk_id)),
    };
    this.#c.emptySource(empty);
    this.#c.invalidSource(invalid);
    const mayDelete = this.#c.deleteUnknown && !empty.trunk && !unidentified.trunk;
    // Whatever a bad row about a number stands for, a trunk that the source has switched off must go,
    // and it cannot while numbers use it.
    const goes = (trunkId: string) => mayDelete && !stays(trunkId);
    const mayDeleteDids = mayDelete && !unidentified.did && !empty.did;

    this.#findDisturbed();
    this.#forgetGone(heldTrunks, heldDids);
    for (const { kind, id, problem } of invalid) {
      this.#report(kind, id, 'rejected', false, { code: problem });
    }

    // A number whose trunk the source does not have (any more) cannot work, and would keep that
    // trunk from being deleted.
    const wantedDids = new Map<string, DesiredItem<DidConfig>>();
    for (const [number, item] of this.#desired.dids ?? []) {
      const trunkId = item.config.trunk_id;
      if (stays(trunkId) || (!mayDelete && this.#edgeTrunks.has(trunkId))) wantedDids.set(number, item);
      else this.#report('did', number, 'rejected', false, { code: 'trunk_not_in_source' });
    }

    // Numbers go before the trunks they use, trunks come before the numbers that need them.
    if (this.#desired.dids) {
      const gone = [...this.#edgeDids.values()]
        .filter((d) => !wantedDids.has(d.number) && (goes(d.trunk_id) || (mayDeleteDids && !heldDids.has(d.number))))
        .map((d) => d.number);
      const refused = (number: string) => this.#desired.dids?.has(number) === true || heldDids.has(number);
      await this.#each(gone, (number) => this.#deleteDid(number, refused(number)));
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
  }

  /** What this process pushed, and the source has not changed since, must still be there. */
  #findDisturbed(): void {
    const { epoch } = this.#c;
    for (const [id, pushed] of epoch.trunks) {
      if (!this.#edgeTrunks.has(id) && this.#desired.trunks.get(id)?.digest === pushed.digest) this.#disturbed('trunk', id);
    }
    for (const [number, digest] of epoch.dids) {
      const item = this.#desired.dids?.get(number);
      if (item?.digest === digest && didDiffers(item.config, this.#edgeDids.get(number))) this.#disturbed('did', number);
      if (item?.digest !== digest || !this.#edgeDids.has(number)) epoch.dids.delete(number);
    }
  }

  /**
   * Counts only at a check that nobody asked for. Another replica has a good reason to have deleted it
   * when an edit was taken back since: a trunk disabled there and enabled here looks just the same.
   */
  #disturbed(kind: 'trunk' | 'did', id: string): void {
    const { epoch, run } = this.#c;
    const key = itemKey(kind, id);
    this.#stillDisturbed.add(key);
    const before = epoch.disturbed.get(key);
    if (before?.open) return;
    const counts = this.#work.check && !this.#work.asked;
    const times = (before?.times ?? 0) + (counts ? 1 : 0);
    epoch.disturbed.set(key, { times, open: true });
    run.disturbed.push({ kind, id, times: counts ? times : 0 });
  }

  /**
   * Items that are not wanted leave the books, also when a guard keeps them on the edge: nobody has
   * looked whether they are right. What stands in the way of a deletion stays.
   */
  #forgetGone(heldTrunks: Set<string>, heldDids: Set<string>): void {
    const { epoch } = this.#c;
    const { trunks, dids, invalid } = this.#desired;
    const invalidKeys = new Set(invalid.map((i) => itemKey(i.kind, i.id)));
    const relevant = (key: string): boolean => {
      if (invalidKeys.has(key)) return true;
      const id = key.slice(key.indexOf(':') + 1);
      const isTrunk = key.startsWith('trunk:');
      if (isTrunk ? trunks.has(id) || heldTrunks.has(id) : dids?.has(id) || heldDids.has(id)) return true;
      const undeleted = epoch.failures.get(key)?.digest === DELETE || epoch.items.get(key)?.status === 'blocked';
      return undeleted && (isTrunk ? this.#edgeTrunks.has(id) : dids !== undefined && this.#edgeDids.has(id));
    };
    for (const key of [...epoch.items.keys()]) if (!relevant(key)) epoch.items.delete(key);
    for (const id of [...epoch.trunks.keys()]) if (!this.#edgeTrunks.has(id)) epoch.trunks.delete(id);
  }

  /** Resolves to the trunks that were refused because a limit is full. */
  async #putTrunks(items: [string, DesiredItem<TrunkConfig>][]): Promise<[string, DesiredItem<TrunkConfig>][]> {
    const { epoch, client, run } = this.#c;
    const overLimit: [string, DesiredItem<TrunkConfig>][] = [];
    const put = async ([id, item]: [string, DesiredItem<TrunkConfig>]): Promise<void> => {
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
      if (reason === 'drift') this.#disturbed('trunk', id);
      const error = await this.#write(async () => {
        const { value } = await client.trunks.put(id, item.config, { signal: run.writes.signal });
        this.#checkConsumer(value.consumer, `the trunk ${id} was just created or replaced there and may have to be removed`);
        // An edge that had to change nothing had what we want: another replica was faster.
        if (reason === 'replaced_elsewhere' && value.updated_at !== onEdge?.updated_at) this.#disturbed('trunk', id);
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
        if (run.failure?.outcome === 'wrong_consumer') return;
        this.#done('trunk', id, true);
        return;
      }
      // The answer was lost, so what the edge has now is not known.
      if (isUnknown(error)) epoch.trunks.delete(id);
      if (isOverLimit(error)) overLimit.push([id, item]);
      this.#failed('trunk', id, item.digest, error);
    };
    await this.#each(items, put);
    return overLimit;
  }

  async #putDids(items: [string, DesiredItem<DidConfig>][]): Promise<void> {
    const { client, epoch, run } = this.#c;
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
        epoch.dids.set(number, item.digest);
      });
      if (error !== undefined) return this.#failed('did', number, item.digest, error);
      run.pushed++;
      this.#done('did', number, true);
    });
  }

  async #deleteDid(number: string, refused: boolean): Promise<void> {
    if (this.#isHeld('did', number, DELETE)) return;
    const { client, run, epoch } = this.#c;
    const error = await this.#write(() => client.dids.delete(number, { signal: run.writes.signal }));
    if (error !== undefined && !isNotFound(error, 'did')) return this.#failed('did', number, DELETE, error);
    this.#edgeDids.delete(number);
    epoch.dids.delete(number);
    // There is room again for a number that was refused because the limit was full.
    for (const [key, failure] of epoch.failures) {
      if (failure.overLimit && key.startsWith('did:')) epoch.failures.delete(key);
    }
    this.#deleted('did', number, refused);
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
        if (throttled || isAboutTheToken(error)) run.failure ??= asRunFailure(error);
      }
      return error ?? new Error('unknown error');
    }
  }

  /** An earlier failure of the same change that is not due again. */
  #isHeld(kind: 'trunk' | 'did', id: string, digest: string): boolean {
    const failure = this.#c.epoch.failures.get(itemKey(kind, id));
    if (!failure || failure.digest !== digest || this.#work.retryRejected || this.#work.force) return false;
    this.#stillFailing.add(itemKey(kind, id));
    return failure.permanent || monotonicMs() < failure.nextAt;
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
    const spread = jitter(Math.min(ITEM_RETRY_MAX_MS, this.#c.retryBaseMs * 2 ** Math.min(attempts, 20)));
    const wait = Math.max(spread, asked);
    this.#stillFailing.add(key);
    failures.set(key, { digest, permanent, attempts, nextAt: monotonicMs() + wait, overLimit: isOverLimit(error) });
    this.#report(kind, id, permanent ? 'rejected' : 'failed', true, {
      ...problemOf(error),
      ...(permanent ? {} : { retryAt: new Date(Date.now() + wait) }),
    });
  }

  #done(kind: 'trunk' | 'did', id: string, acted: boolean): void {
    const disturbed = this.#c.epoch.disturbed.get(itemKey(kind, id));
    if (disturbed) disturbed.open = false;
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

/** `undefined` when the consumer is the right one. */
export function wrongConsumer(expected: string, actual: string, how?: string): RunFailure | undefined {
  if (actual === expected) return undefined;
  const text = `the token belongs to consumer ${actual}, not to ${expected}${how ? ` (${how})` : ''}; the sync writes nothing more`;
  return new RunFailure('wrong_consumer', 'consumer', new Error(text));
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

function problemOf(error: unknown): Pick<SyncResult, 'code' | 'field' | 'problem' | 'message'> {
  if (!(error instanceof GossipError)) return { code: 'internal_error' };
  const details: Readonly<Record<string, unknown>> = error instanceof GossipApiError ? error.details : {};
  const text = (name: string) => (typeof details[name] === 'string' ? (details[name] as string) : undefined);
  return { code: error.code, field: text('field'), problem: text('problem') ?? text('reason'), message: error.message };
}
