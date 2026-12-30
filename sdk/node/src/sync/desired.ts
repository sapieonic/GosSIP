import { createHmac, randomBytes } from 'node:crypto';
import { E164, TRUNK_ID } from '../ids.js';
import type { DidConfig, TrunkConfig } from '../types.js';

/** What the application wants the edge to have. */
export interface TrunkSourceData {
  /** Every trunk that should be on the edge. Leave a disabled one out. */
  trunks: { id: string; config: TrunkConfig }[];
  /**
   * Every number that should be on the edge. Leave `dids` out altogether when the application does
   * not manage numbers with this sync: numbers on the edge are then not touched. An empty list
   * deletes nothing without `allowEmpty`.
   */
  dids?: { number: string; config: DidConfig }[] | undefined;
}

export interface DesiredItem<C> {
  config: C;
  /** Tells whether the data changed since the last push, the password included. */
  digest: string;
}

/** An entry of the source that cannot be sent. What it is about stays on the edge as it is. */
export interface InvalidItem {
  kind: 'trunk' | 'did';
  /** As the source gave it, or `(no id 1)`, `(no id 2)` … when there is no text to show. */
  id: string;
  problem:
    /** No id, or one the edge could not have, such as a number without its `+`. */
    | 'no_id_in_source'
    | 'invalid_id_in_source'
    | 'duplicate_in_source'
    /** No `config`, or one that is not an object. */
    | 'no_config_in_source'
    /** A number whose `config.trunk_id` is missing or cannot be the id of a trunk. */
    | 'invalid_trunk_id_in_source'
    | 'not_serialisable';
}

export interface Desired {
  trunks: Map<string, DesiredItem<TrunkConfig>>;
  /** `undefined`: the source does not manage numbers. */
  dids: Map<string, DesiredItem<DidConfig>> | undefined;
  invalid: InvalidItem[];
  /** An entry without a usable id could be any item on the edge: a trunk like that stops every deletion, a number that of numbers. */
  unidentified: { trunk: boolean; did: boolean };
  /** Digest of everything, to see whether the source changed while a run was at work. */
  digest: string;
}

/**
 * Digests of configurations. They are keyed with a random key that never leaves the process:
 * a plain hash of a trunk would let whoever sees it test guesses of a weak password.
 */
export class Digester {
  readonly #key = randomBytes(32);

  of(value: unknown): string {
    return createHmac('sha256', this.#key).update(canonicalJson(value)).digest('base64');
  }
}

/** JSON with sorted keys, without `undefined`: what would be sent, whatever the key order. */
export function canonicalJson(value: unknown): string {
  return JSON.stringify(value, (_key, v: unknown) =>
    typeof v === 'object' && v !== null && !Array.isArray(v)
      ? Object.fromEntries(Object.entries(v).sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0)))
      : v,
  );
}

/**
 * Lists the edge uses as sets: a destination, a caller id or a source address matches any entry
 * (internal/trunks target.go and sources.go). It compares them in order, though, and replaces the
 * trunk when a query without ORDER BY returns the rows differently. `codecs` is not among them:
 * its order is a preference.
 */
const SETS = ['allowed_prefixes', 'allowed_caller_ids', 'inbound_source_cidrs'] as const;

/** Sorted, without repeats; anything that is not a list of strings is left for the edge to refuse. */
export function asSet<T>(list: T): T {
  if (!Array.isArray(list) || !list.every((v) => typeof v === 'string')) return list;
  return [...new Set(list)].sort() as T;
}

/** The trunk as it is sent: the same trunk always reads the same. An empty set means the same as none. */
function canonicalTrunk(config: TrunkConfig): TrunkConfig {
  const out = { ...config };
  for (const name of SETS) {
    out[name] = asSet(out[name]);
    if (out[name] === undefined || out[name]?.length === 0) delete out[name];
  }
  return out;
}

/** Checks and indexes what the source returned. Throws when it is not usable as a whole. */
export function readDesired(data: unknown, digester: Digester): Desired {
  const { trunks, dids } = (data ?? {}) as { trunks?: unknown; dids?: unknown };
  if (!Array.isArray(trunks)) throw new TypeError('the source did not return an array of trunks');
  if (dids !== undefined && !Array.isArray(dids)) throw new TypeError('the source returned dids that are not an array');

  const invalid: InvalidItem[] = [];
  const unidentified = { trunk: false, did: false };

  // A mistake in the mapping (a column that was renamed, a number without its `+`) must never look like
  // a wish to delete. So an entry is either usable, or it protects whatever it can be about: its own
  // item when the id is good, everything of its kind when it is not.
  const index = <C>(
    kind: 'trunk' | 'did',
    idField: string,
    idPattern: RegExp,
    entries: unknown[],
    problemOf: (config: C) => InvalidItem['problem'] | undefined,
    canonical: (config: C) => C,
  ): Map<string, DesiredItem<C>> => {
    const items = new Map<string, DesiredItem<C>>();
    const seen = new Set<string>();
    const repeated = new Set<string>();
    const unusable = new Map<string, InvalidItem['problem']>();
    let withoutId = 0;
    for (const entry of entries) {
      const record = isRecord(entry) ? entry : {};
      const id = record[idField];
      if (typeof id !== 'string' || !idPattern.test(id)) {
        const missing = id === undefined || id === null || id === '';
        unidentified[kind] = true;
        invalid.push({
          kind,
          id: typeof id === 'string' && id !== '' ? id : `(no id ${++withoutId})`,
          problem: missing ? 'no_id_in_source' : 'invalid_id_in_source',
        });
        continue;
      }
      if (seen.has(id)) repeated.add(id);
      seen.add(id);
      const given = record['config'];
      const problem = isRecord(given) ? problemOf(given as C) : 'no_config_in_source';
      if (problem) {
        unusable.set(id, problem);
        continue;
      }
      try {
        const config = canonical(given as C);
        items.set(id, { config, digest: digester.of(config) });
      } catch {
        // A BigInt from a database driver, a cycle: this one cannot be sent, the others can.
        unusable.set(id, 'not_serialisable');
      }
    }
    for (const [id, problem] of unusable) if (!repeated.has(id)) invalid.push({ kind, id, problem });
    // Which copy is right is not for the SDK to guess: the item stays as it is on the edge.
    for (const id of repeated) {
      items.delete(id);
      invalid.push({ kind, id, problem: 'duplicate_in_source' });
    }
    return items;
  };

  const trunkItems = index<TrunkConfig>('trunk', 'id', TRUNK_ID, trunks, () => undefined, canonicalTrunk);
  const didItems =
    dids === undefined
      ? undefined
      : index<DidConfig>(
          'did',
          'number',
          E164,
          dids,
          ({ trunk_id: id }) => (typeof id === 'string' && TRUNK_ID.test(id) ? undefined : 'invalid_trunk_id_in_source'),
          (config) => config,
        );
  // A query without ORDER BY gives the rows in any order. That is no change, and no new error.
  const order = ({ kind, id, problem }: InvalidItem) => `${kind} ${id} ${problem}`;
  invalid.sort((a, b) => (order(a) < order(b) ? -1 : order(a) > order(b) ? 1 : 0));
  const digests = (items: Map<string, DesiredItem<unknown>>) => [...items].map(([id, i]) => [id, i.digest]).sort();
  return {
    trunks: trunkItems,
    dids: didItems,
    invalid,
    unidentified,
    digest: digester.of([digests(trunkItems), didItems && digests(didItems), invalid]),
  };
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}
