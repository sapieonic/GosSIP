// The checks of the real edge on a request, for FakeEdge. The limits of the bodies come from the
// contract (src/generated/request-schemas.ts). The other rules are not in a schema and follow the
// edge's own code; test/e2e/fake-edge.test.ts sends random requests to both and compares.
import type { Trunk } from '../types.js';

export interface Violation {
  /** Dotted, for example `auth.username` or `codecs.0`; `body` for the whole request. */
  field: string;
  /** The word of the schema that is not met. */
  problem: string;
}

type Schema = { readonly [word: string]: unknown };
type Check = (limit: never, value: never, schema: Schema, path: readonly string[]) => boolean | Violation[];

const isObject = (v: unknown): v is Record<string, unknown> => typeof v === 'object' && v !== null && !Array.isArray(v);
const isType = (type: string, value: unknown): boolean => {
  if (type === 'null') return value === null;
  if (type === 'array') return Array.isArray(value);
  if (type === 'object') return isObject(value);
  if (type === 'integer') return Number.isInteger(value);
  return typeof value === type;
};

/** One entry per word of JSON Schema: whether it is met, or the violations further down. A word is about one type only. */
const string = (check: (limit: never, value: string) => boolean): Check => (limit, value) => typeof value !== 'string' || check(limit, value);
const number = (check: (limit: never, value: number) => boolean): Check => (limit, value) => typeof value !== 'number' || check(limit, value);
const list = (check: (limit: never, value: unknown[]) => boolean): Check => (limit, value) => !Array.isArray(value) || check(limit, value);

const WORDS: Record<string, Check> = {
  type: (types: string | string[], value: unknown) => [types].flat().some((type) => isType(type, value)),
  enum: (values: unknown[], value: unknown) => values.includes(value),
  pattern: string((pattern: string, value) => new RegExp(pattern, 'u').test(value)),
  format: string((format: string, value) => format !== 'uri' || isUri(value)),
  // In characters, not in UTF-16 units.
  minLength: string((min: number, value) => [...value].length >= min),
  maxLength: string((max: number, value) => [...value].length <= max),
  minimum: number((min: number, value) => value >= min),
  maximum: number((max: number, value) => value <= max),
  exclusiveMinimum: number((min: number, value) => value > min),
  minItems: list((min: number, value) => value.length >= min),
  maxItems: list((max: number, value) => value.length <= max),
  uniqueItems: list((_, value) => new Set(value).size === value.length),
  items: (items: Schema, value: unknown, _, path) =>
    Array.isArray(value) ? value.flatMap((v, i) => violations(items, v, [...path, String(i)])) : true,
  required: (names: string[], value: unknown) => !isObject(value) || names.every((name) => name in value),
  maxProperties: (max: number, value: unknown) => !isObject(value) || Object.keys(value).length <= max,
  // The edge names no field for a wrong name.
  propertyNames: (names: Schema, value: unknown) =>
    isObject(value) ? Object.keys(value).flatMap((name) => violations(names, name)) : true,
  properties: (properties: Record<string, Schema>, value: unknown, _, path) =>
    isObject(value)
      ? Object.entries(properties).flatMap(([name, s]) => (name in value ? violations(s, value[name], [...path, name]) : []))
      : true,
  additionalProperties: (rest: Schema | false, value: unknown, schema, path) => {
    if (!isObject(value)) return true;
    const others = Object.keys(value).filter((name) => !(name in ((schema['properties'] ?? {}) as object)));
    return rest === false ? others.length === 0 : others.flatMap((name) => violations(rest, value[name], [...path, name]));
  },
  allOf: (parts: Schema[], value: unknown, _, path) => parts.flatMap((part) => violations(part, value, path)),
  if: (condition: Schema, value: unknown, schema, path) =>
    violations(condition, value, path).length > 0 || violations((schema['then'] ?? {}) as Schema, value, path),
  then: () => true, // read by `if`
};

/** Everything that is wrong with `value`; the edge names one of them, not always the first. */
export function violations(schema: Schema, value: unknown, path: readonly string[] = []): Violation[] {
  return Object.entries(schema).flatMap(([word, limit]) => {
    const check = WORDS[word];
    if (!check) throw new Error(`the fake edge does not know the word ${word} in a schema`);
    const result = check(limit as never, value as never, schema, path);
    if (typeof result !== 'boolean') return result;
    return result ? [] : [{ field: path.join('.') || 'body', problem: word }];
  });
}

// --- URLs ------------------------------------------------------------------------------------------

/** An absolute URL as Go's parser takes it. */
function isUri(value: string): boolean {
  if (/[\u0000-\u001f\u007f]/.test(value)) return false;
  const parts = /^[a-z][a-z0-9+.-]*:(?:\/\/([^/?#]*))?([^?#]*)/i.exec(value);
  if (!parts) return false;
  const [, authority = '', path = ''] = parts;
  if (/%(?![0-9a-f]{2})/i.test(path)) return false;
  const host = authority.slice(authority.lastIndexOf('@') + 1);
  return /^(\[[0-9a-f:.]+\]|[^\s"<>\\^`{|}%:[\]]*)(:[0-9]*)?$/i.test(host);
}

/**
 * Whether the edge takes this URL for a consumer with these allowed prefixes; without prefixes,
 * whether it takes it for any. The edge calls what it does not take `url_not_allowed`.
 */
export function isUrlAllowed(url: string, secure: string, prefixes: string[] | undefined, allowInsecure: boolean): boolean {
  const own = parseUrl(url);
  const insecure = secure.slice(0, -1);
  if (!own || !(own.scheme === secure || (allowInsecure && own.scheme === insecure))) return false;
  if (!prefixes) return true;
  return prefixes.some((prefix) => {
    const p = parseUrl(prefix);
    if (!p || p.scheme !== own.scheme || p.host !== own.host || p.port !== own.port) return false;
    // At a segment's end: /api/v1 covers /api/v1/x, not /api/v10.
    return own.path === p.path || own.path.startsWith(p.path.endsWith('/') ? p.path : `${p.path}/`);
  });
}

const DEFAULT_PORTS: Record<string, string> = { https: '443', wss: '443', http: '80', ws: '80' };

function parseUrl(url: string): { scheme: string; host: string; port: string; path: string } | undefined {
  const parts = /^([a-z][a-z0-9+.-]*):\/\/(\[[0-9a-f:.]+\]|[^/?#:@[\]]+)(?::([0-9]*))?(\/[^?#]*)?(\?[^#]*)?$/i.exec(url);
  if (!parts || !isUri(url)) return undefined;
  const [, scheme = '', host = '', port, path = '/'] = parts;
  // Exactly as it goes over the wire, and without a segment that a server could read as another path.
  if (!/^(?:[A-Za-z0-9\-._~!$&'()*+,=:@[\]/]|%[0-9a-f]{2})*$/i.test(path)) return undefined;
  if (/%(?:5c|2f|2e|00|ef%bc%(?:8e|8f|bc))|(?:\.|%20|%0[9a-d])(?:\/|$)/i.test(path)) return undefined;
  const lower = scheme.toLowerCase();
  return { scheme: lower, host: host.toLowerCase().replace(/\.$/, ''), port: port || (DEFAULT_PORTS[lower] ?? ''), path };
}

// --- Addresses -------------------------------------------------------------------------------------

/** The ranges the edge refuses as a trunk's address or source. */
const RANGES = (
  [
    ['0.0.0.0/8', 'reserved_address'],
    ['10.0.0.0/8', 'private_address'],
    ['100.64.0.0/10', 'private_address'],
    ['127.0.0.0/8', 'loopback_address'],
    ['169.254.0.0/16', 'link_local_address'],
    ['172.16.0.0/12', 'private_address'],
    ['192.0.0.0/24', 'reserved_address'],
    ['192.88.99.0/24', 'reserved_address'],
    ['192.168.0.0/16', 'private_address'],
    ['198.18.0.0/15', 'reserved_address'],
    ['224.0.0.0/3', 'reserved_address'],
  ] as const
).map(([cidr, problem]) => ({ range: parseCidr(cidr)!, problem }));

interface Range {
  first: number;
  last: number;
  bits: number;
  /** Bits after the prefix are set, as in 10.0.0.1/8. */
  hasHostBits: boolean;
}

function parseCidr(cidr: string): Range | undefined {
  const [address = '', length = ''] = cidr.split('/');
  const octets = address.split('.');
  // Go refuses a leading zero and a number that is too large.
  if (octets.length !== 4 || ![...octets, length].every((n) => /^(0|[1-9][0-9]*)$/.test(n))) return undefined;
  const bits = Number(length);
  if (octets.some((n) => Number(n) > 255) || bits > 32) return undefined;
  const value = octets.reduce((sum, n) => sum * 256 + Number(n), 0);
  const size = 2 ** (32 - bits);
  const first = value - (value % size);
  return { first, last: first + size - 1, bits, hasHostBits: first !== value };
}

const isAddress = (host: string): boolean => parseCidr(`${host}/32`) !== undefined;

function rangeProblem({ first, last }: Range, allowPrivate: boolean): string | undefined {
  return RANGES.find(
    ({ range, problem }) =>
      range.first <= last && first <= range.last && !(allowPrivate && (problem === 'private_address' || problem === 'loopback_address')),
  )?.problem;
}

/** Why the edge refuses a source, as the `problem` of an `invalid_request`. */
export function sourceProblem(cidr: string, allowPrivate: boolean): string | undefined {
  const range = parseCidr(cidr);
  if (!range || range.hasHostBits) return 'invalid_cidr';
  return range.bits < 16 ? 'too_broad' : rangeProblem(range, allowPrivate);
}

/**
 * The addresses of a trunk's host, or why the edge refuses it, as the `problem` of an
 * `invalid_trunk_host`. `lookUp` answers `null` when the name server does not.
 */
export function resolveHost(host: string, lookUp: (name: string) => string[] | null, allowPrivate: boolean): string[] | string {
  const name = host.replace(/^\[/, '').replace(/\]$/, '').replace(/\.$/, '');
  if (!isAddress(name)) {
    const labels = name.split('.');
    if (name.length > 253 || /^[0-9]*$/.test(labels.at(-1)!) || !labels.every((l) => /^(?!-)[a-z0-9-]{1,63}(?<!-)$/i.test(l))) {
      return 'invalid_host';
    }
  }
  const addresses = isAddress(name) ? [name] : lookUp(host);
  if (addresses === null) return 'unresolvable';
  if (addresses.length === 0) return 'no_addresses';
  for (const address of addresses) {
    const range = parseCidr(`${address}/32`);
    const problem = range && rangeProblem(range, allowPrivate);
    if (problem) return problem;
  }
  return [...new Set(addresses)];
}

// --- Dialling --------------------------------------------------------------------------------------

const matchesAny = (number: string, prefixes: readonly string[]) => prefixes.length === 0 || prefixes.some((p) => number.startsWith(p));

/** Whether a number written in the trunk's format still is the same number for the carrier. */
function isDialable(number: string, { number_format: format, country_code: country }: Trunk): boolean {
  const digits = number.slice(1);
  if (format === 'e164_plus') return true;
  if (format === 'e164_digits') return !digits.startsWith('00');
  if (!digits.startsWith(country) || digits === country) return true; // written with 00 in front
  const national = digits.slice(country.length);
  // The carrier takes 00 for an international number, and one 0 for the start of a national one.
  return !national.startsWith('0');
}

export type DialProblem = { code: 'invalid_request'; field: 'to' | 'from'; problem: string } | { code: 'destination_not_allowed' };

/** Why the edge does not dial these numbers on this trunk. */
export function dialProblem(to: string, from: string, trunk: Trunk): DialProblem | undefined {
  for (const [field, value] of [['to', to], ['from', from]] as const) {
    if (!isDialable(value, trunk)) return { code: 'invalid_request', field, problem: 'number_not_dialable_on_trunk' };
  }
  if (!matchesAny(to, trunk.allowed_prefixes)) return { code: 'destination_not_allowed' };
  if (!matchesAny(from, trunk.allowed_caller_ids)) return { code: 'invalid_request', field: 'from', problem: 'caller_id_not_allowed' };
  return undefined;
}
