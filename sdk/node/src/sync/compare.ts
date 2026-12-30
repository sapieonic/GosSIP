import type { Did, DidConfig, Trunk, TrunkConfig } from '../types.js';
import { asSet, canonicalJson } from './desired.js';

/** What this process knows about a trunk it pushed under the current boot id. */
export interface PushedTrunk {
  /** Digest of the configuration it sent, password included. */
  digest: string;
  /** `updated_at` in the edge's answer: a later value means somebody replaced the trunk since. */
  updatedAt: string;
  addresses: string;
  view: string;
  /** The name server gives changing answers, so `updated_at` no longer says anything. */
  unstableDns: boolean;
}

export type PutReason = 'missing' | 'first_push' | 'changed' | 'drift' | 'replaced_elsewhere' | 'forced';

/**
 * The settings of a trunk as the edge shows them. Compared with what the edge itself answered to
 * our PUT, never with our configuration: the edge fills in defaults, and copying those rules here
 * would turn every new default into a trunk that is replaced on each check.
 *
 * Without `inbound_source_cidrs` the edge shows the resolved addresses in their place. Those
 * change with DNS, so only "still the default" is kept.
 */
export function trunkView(config: TrunkConfig, trunk: Trunk): string {
  const defaultSources = canonicalJson(asSet(trunk.resolved_addresses.map((a) => `${a}/32`)));
  const sources = canonicalJson(asSet(trunk.inbound_source_cidrs));
  return canonicalJson({
    host: trunk.host,
    port: trunk.port,
    transport: trunk.transport,
    auth: trunk.auth,
    register: trunk.register,
    number_format: trunk.number_format,
    country_code: trunk.country_code,
    caller_id_header: trunk.caller_id_header,
    allowed_prefixes: asSet(trunk.allowed_prefixes),
    allowed_caller_ids: asSet(trunk.allowed_caller_ids),
    inbound_source_cidrs: config.inbound_source_cidrs?.length ? sources : sources === defaultSources,
    max_channels: trunk.max_channels,
    cps: trunk.cps,
    codecs: trunk.codecs,
    options: trunk.options,
  });
}

export function pushedTrunk(config: TrunkConfig, digest: string, trunk: Trunk, unstableDns: boolean): PushedTrunk {
  return {
    digest,
    updatedAt: trunk.updated_at,
    // In the order given: the edge compares them in order too (internal/trunks record.unchanged).
    addresses: trunk.resolved_addresses.join(','),
    view: trunkView(config, trunk),
    unstableDns,
  };
}

/**
 * Whether a trunk must be pushed, and why. `undefined` means leave it alone, which matters: a PUT
 * resolves the host again, and when the name server answers differently (another order is enough)
 * the edge replaces the trunk, restarts its registration and forgets its state. So a check that
 * finds nothing wrong must not PUT.
 */
export function trunkPutReason(
  config: TrunkConfig,
  digest: string,
  onEdge: Trunk | undefined,
  pushed: PushedTrunk | undefined,
): PutReason | undefined {
  if (!onEdge) return 'missing';
  // The edge never returns a password, so what an earlier process pushed cannot be judged.
  if (!pushed) return 'first_push';
  if (pushed.digest !== digest) return 'changed';
  if (trunkView(config, onEdge) !== pushed.view) return 'drift';
  if (
    onEdge.updated_at !== pushed.updatedAt &&
    config.auth.password !== undefined &&
    !pushed.unstableDns &&
    onEdge.resolved_addresses.join(',') === pushed.addresses
  ) {
    // Replaced by somebody else, with the same visible settings and the same addresses. The edge
    // ignores an identical PUT, so what differs is the password.
    return 'replaced_elsewhere';
  }
  return undefined;
}

/** A number has no hidden fields, so the edge's own list decides. */
export function didDiffers(config: DidConfig, onEdge: Did | undefined): boolean {
  return (
    !onEdge ||
    onEdge.trunk_id !== config.trunk_id ||
    onEdge.offer_url !== (config.offer_url ?? null) ||
    onEdge.fallback_clip_id !== (config.fallback_clip_id ?? null)
  );
}
