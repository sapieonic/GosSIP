import { readApi } from './support.js';

type Schema = Record<string, unknown>;
const files = new Map<string, Schema>();

function load(file: string): Schema {
  let schema = files.get(file);
  if (!schema) files.set(file, (schema = JSON.parse(readApi(`schemas/${file}`)) as Schema));
  return schema;
}

/**
 * Validates against `api/schemas/<ref>` (for example `ws-mark.json#/$defs/from_edge`) and returns
 * the first problem, or undefined. It covers the keywords the schemas in use need and throws on
 * any other, so a new keyword there cannot pass unchecked.
 */
export function schemaProblem(ref: string, value: unknown): string | undefined {
  const [file = '', pointer = ''] = ref.replace(/^schemas\//, '').split('#');
  return check(resolve(file, pointer), value, file, '$');
}

function resolve(file: string, pointer: string): Schema {
  let node: unknown = load(file);
  for (const key of pointer.split('/').filter(Boolean)) node = (node as Schema)[key];
  if (node === undefined) throw new Error(`no schema at ${file}#${pointer}`);
  return node as Schema;
}

const same = (a: unknown, b: unknown): boolean => JSON.stringify(a) === JSON.stringify(b);

function hasType(type: string, v: unknown): boolean {
  switch (type) {
    case 'object':
      return typeof v === 'object' && v !== null && !Array.isArray(v);
    case 'integer':
      return Number.isInteger(v);
    case 'null':
      return v === null;
    case 'string':
    case 'boolean':
      return typeof v === type;
    default:
      throw new Error(`type ${type} is not supported`);
  }
}

function check(schema: Schema, v: unknown, file: string, at: string): string | undefined {
  const sub = (s: unknown, value = v, where = at): string | undefined => check(s as Schema, value, file, where);
  const isObject = hasType('object', v);
  const object = (isObject ? v : {}) as Record<string, unknown>;
  const has = (k: string): boolean => Object.hasOwn(object, k);

  for (const [key, arg] of Object.entries(schema)) {
    let ok = true;
    switch (key) {
      case '$schema':
      case '$defs':
      case 'title':
      case 'description':
      case 'examples':
      case 'default':
      case 'format': // an annotation in JSON Schema 2020-12
      case 'then':
      case 'else':
        break;
      case '$ref': {
        const [f, pointer = ''] = (arg as string).split('#');
        const target = f || file;
        const problem = check(resolve(target, pointer), v, target, at);
        if (problem) return problem;
        break;
      }
      case 'type':
        ok = [arg].flat().some((t) => hasType(t as string, v));
        break;
      case 'enum':
        ok = (arg as unknown[]).some((x) => same(x, v));
        break;
      case 'const':
        ok = same(arg, v);
        break;
      case 'minimum':
        ok = typeof v !== 'number' || v >= (arg as number);
        break;
      case 'maximum':
        ok = typeof v !== 'number' || v <= (arg as number);
        break;
      case 'minLength':
        ok = typeof v !== 'string' || [...v].length >= (arg as number);
        break;
      case 'maxLength':
        ok = typeof v !== 'string' || [...v].length <= (arg as number);
        break;
      case 'pattern':
        ok = typeof v !== 'string' || new RegExp(arg as string, 'u').test(v);
        break;
      case 'required':
        ok = !isObject || (arg as string[]).every(has);
        break;
      case 'maxProperties':
        ok = Object.keys(object).length <= (arg as number);
        break;
      case 'propertyNames':
        ok = Object.keys(object).every((k) => !sub(arg, k));
        break;
      case 'properties':
        for (const [name, s] of Object.entries(arg as Schema)) {
          const problem = has(name) ? sub(s, object[name], `${at}.${name}`) : undefined;
          if (problem) return problem;
        }
        break;
      case 'additionalProperties':
        for (const name of Object.keys(object)) {
          if (Object.hasOwn((schema.properties ?? {}) as Schema, name)) continue;
          if (arg === false || sub(arg, object[name])) return `${at}.${name}: additionalProperties`;
        }
        break;
      case 'anyOf':
        ok = (arg as unknown[]).some((s) => !sub(s));
        break;
      case 'oneOf':
        ok = (arg as unknown[]).filter((s) => !sub(s)).length === 1;
        break;
      case 'not':
        ok = sub(arg) !== undefined;
        break;
      case 'allOf':
        for (const s of arg as unknown[]) {
          const problem = sub(s);
          if (problem) return problem;
        }
        break;
      case 'if': {
        const branch = sub(arg) ? schema.else : schema.then;
        const problem = branch ? sub(branch) : undefined;
        if (problem) return problem;
        break;
      }
      default:
        throw new Error(`schema keyword ${key} is not supported`);
    }
    if (!ok) return `${at}: ${key}`;
  }
  return undefined;
}
