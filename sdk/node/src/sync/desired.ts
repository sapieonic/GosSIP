import { createHmac, randomBytes } from 'node:crypto';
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

export interface InvalidItem {
  kind: 'trunk' | 'did';
  id: string;
  problem: 'duplicate_in_source' | 'no_id_in_source' | 'not_serialisable';
}

export interface Desired {
  trunks: Map<string, DesiredItem<TrunkConfig>>;
  /** `undefined`: the source does not manage numbers. */
  dids: Map<string, DesiredItem<DidConfig>> | undefined;
  invalid: InvalidItem[];
  /** An entry without an id could be any item on the edge, so nothing of its kind may be deleted. */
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

/** Checks and indexes what the source returned. Throws when it is not usable as a whole. */
export function readDesired(data: unknown, digester: Digester): Desired {
  const { trunks, dids } = (data ?? {}) as { trunks?: unknown; dids?: unknown };
  if (!Array.isArray(trunks)) throw new TypeError('the source did not return an array of trunks');
  if (dids !== undefined && !Array.isArray(dids)) throw new TypeError('the source returned dids that are not an array');

  const invalid: InvalidItem[] = [];
  const unidentified = { trunk: false, did: false };

  const index = <C>(kind: 'trunk' | 'did', idField: string, entries: unknown[]): Map<string, DesiredItem<C>> => {
    const items = new Map<string, DesiredItem<C>>();
    const seen = new Set<string>();
    const repeated = new Set<string>();
    const unusable = new Set<string>();
    for (const [i, entry] of entries.entries()) {
      const record = (typeof entry === 'object' && entry !== null ? entry : {}) as Record<string, unknown>;
      const id = record[idField];
      if (typeof id !== 'string' || id === '') {
        unidentified[kind] = true;
        invalid.push({ kind, id: `(entry ${i})`, problem: 'no_id_in_source' });
        continue;
      }
      if (seen.has(id)) repeated.add(id);
      seen.add(id);
      try {
        const config = (record['config'] ?? {}) as C;
        items.set(id, { config, digest: digester.of(config) });
      } catch {
        // A BigInt from a database driver, a cycle: this one cannot be sent, the others can.
        unusable.add(id);
      }
    }
    for (const id of unusable) if (!repeated.has(id)) invalid.push({ kind, id, problem: 'not_serialisable' });
    // Which copy is right is not for the SDK to guess: the item stays as it is on the edge.
    for (const id of repeated) {
      items.delete(id);
      invalid.push({ kind, id, problem: 'duplicate_in_source' });
    }
    return items;
  };

  const trunkItems = index<TrunkConfig>('trunk', 'id', trunks);
  const didItems = dids === undefined ? undefined : index<DidConfig>('did', 'number', dids);
  const digests = (items: Map<string, DesiredItem<unknown>>) => [...items].map(([id, i]) => [id, i.digest]).sort();
  return {
    trunks: trunkItems,
    dids: didItems,
    invalid,
    unidentified,
    digest: digester.of([digests(trunkItems), didItems && digests(didItems), invalid]),
  };
}
