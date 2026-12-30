// A minimal check that an answer has the fields the SDK and its callers rely on. It is not a
// schema validator: unknown fields and new enum values pass, because the edge may add both within
// v1. A failure names the field, never the value.

export type Check = (value: unknown, path: string) => string | undefined;

export const str: Check = (v, p) => (typeof v === 'string' ? undefined : `${p} is not a string`);
export const num: Check = (v, p) => (typeof v === 'number' ? undefined : `${p} is not a number`);
export const bool: Check = (v, p) => (typeof v === 'boolean' ? undefined : `${p} is not a boolean`);
export const nullable =
  (inner: Check): Check =>
  (v, p) =>
    v === null ? undefined : inner(v, p);
export const optional =
  (inner: Check): Check =>
  (v, p) =>
    v === undefined ? undefined : inner(v, p);
export const arr =
  (item: Check): Check =>
  (v, p) => {
    if (!Array.isArray(v)) return `${p} is not an array`;
    for (const [i, e] of v.entries()) {
      const problem = item(e, `${p}[${i}]`);
      if (problem) return problem;
    }
    return undefined;
  };
export const obj =
  (fields: Record<string, Check>): Check =>
  (v, p) => {
    if (typeof v !== 'object' || v === null || Array.isArray(v)) return `${p} is not an object`;
    for (const [name, check] of Object.entries(fields)) {
      const problem = check((v as Record<string, unknown>)[name], `${p}.${name}`);
      if (problem) return problem;
    }
    return undefined;
  };

export const callShape = obj({
  id: str,
  direction: str,
  state: str,
  to: str,
  from: str,
  trunk_id: str,
  status: nullable(str),
  reason: nullable(str),
  answered: bool,
});

export const recordingShape = obj({ call_id: str, status: str });

export const trunkShape = obj({
  id: str,
  host: str,
  port: num,
  transport: str,
  resolved_addresses: arr(str),
  auth: obj({ mode: str, username: nullable(str), realm: nullable(str), password_set: bool }),
  register: obj({ enabled: bool, expires_s: num, contact_user: nullable(str) }),
  number_format: str,
  country_code: str,
  caller_id_header: str,
  allowed_prefixes: arr(str),
  allowed_caller_ids: arr(str),
  inbound_source_cidrs: arr(str),
  max_channels: num,
  cps: num,
  codecs: arr(str),
  options: obj({ enabled: bool, interval_s: num }),
  state: str,
  updated_at: str,
});

export const didShape = obj({
  number: str,
  trunk_id: str,
  offer_url: nullable(str),
  fallback_clip_id: nullable(str),
});

export const pageShape = (item: Check): Check => obj({ items: arr(item), next_cursor: nullable(str) });

export const trunkCheckShape = obj({ trunk_id: str, kind: str, result: str, trunk_state: str });

export const healthShape = obj({
  status: str,
  version: str,
  boot_id: str,
  draining: bool,
  consumer: optional(str),
  trunks: optional(arr(obj({ id: str, state: str, registration_state: str, active_channels: num }))),
});

export const errorShape = obj({ error: obj({ code: str, message: str }) });
