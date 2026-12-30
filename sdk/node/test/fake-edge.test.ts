import { describe, expect, it } from 'vitest';
import type { CallCreateRequest, DidConfig, TrunkConfig } from '../src/index.js';
import { requestSchemas } from '../src/generated/request-schemas.js';
import { FakeEdge } from '../src/testing/index.js';
import { violations } from '../src/testing/request-checks.js';
import { clientFor, number, trunk } from './support.js';

const DID = number(1);
const STREAM = 'wss://voice.example.com/media?token=T0';

async function refusal(work: Promise<unknown>): Promise<unknown[]> {
  const error = (await work.then(
    () => expect.fail('not refused'),
    (e: unknown) => e,
  )) as { status: number; code: string; details: Record<string, unknown> };
  return [error.status, error.code, error.details['field'], error.details['problem']].filter((v) => v !== undefined);
}

// test/e2e/fake-edge.test.ts compares the rules themselves with the real edge.
describe('FakeEdge refuses what the edge refuses', () => {
  const badTrunks: [Partial<Record<keyof TrunkConfig | 'extra', unknown>>, unknown[]][] = [
    [{ auth: null }, [400, 'invalid_request', 'auth', 'type']],
    [{ auth: { mode: 'digest', username: 'u' } }, [400, 'invalid_request', 'auth', 'required']],
    [{ auth: { mode: 'ip' }, register: { enabled: true } }, [400, 'invalid_request', 'auth.mode', 'enum']],
    [{ transport: 'tls' }, [400, 'invalid_request', 'transport', 'enum']],
    [{ country_code: '+91' }, [400, 'invalid_request', 'country_code', 'pattern']],
    [{ codecs: ['pcma', 'opus'] }, [400, 'invalid_request', 'codecs.1', 'enum']],
    [{ allowed_prefixes: ['91'] }, [400, 'invalid_request', 'allowed_prefixes.0', 'pattern']],
    [{ options: { interval_s: 1 } }, [400, 'invalid_request', 'options.interval_s', 'minimum']],
    [{ extra: 1 }, [400, 'invalid_request', 'body', 'additionalProperties']],
    [{ inbound_source_cidrs: ['198.51.100.1/24'] }, [400, 'invalid_request', 'inbound_source_cidrs[0]', 'invalid_cidr']],
    [{ inbound_source_cidrs: ['198.0.0.0/8'] }, [400, 'invalid_request', 'inbound_source_cidrs[0]', 'too_broad']],
    [{ host: '203.0.113.7:5060' }, [422, 'invalid_trunk_host', 'invalid_host']],
    [{ host: '172.20.0.1' }, [422, 'invalid_trunk_host', 'private_address']],
    [{ host: '169.254.169.254' }, [422, 'invalid_trunk_host', 'link_local_address']],
  ];
  it.each(badTrunks)('a trunk with %o', async (change, expected) => {
    const edge = new FakeEdge();
    const config = { ...trunk(), ...change } as TrunkConfig;
    expect(await refusal(clientFor(edge).trunks.put('main', config))).toEqual(expected);
    expect(edge.trunkIds).toEqual([]);
    expect(() => edge.setTrunk('main', config)).toThrow('refused');
  });

  it('a private address only without allowPrivateTrunkHosts', async () => {
    const edge = new FakeEdge({ allowPrivateTrunkHosts: true });
    expect((await clientFor(edge).trunks.put('main', trunk({ host: '127.0.0.5' }))).value.resolved_addresses).toEqual(['127.0.0.5']);
  });

  it('a clip that is not installed, and a URL that is not allowed', async () => {
    const edge = new FakeEdge({ clips: ['busy'], allowedUrlPrefixes: ['https://voice.example.com/hooks'], allowInsecureUrls: false });
    edge.setTrunk('main', trunk());
    const put = (config: Partial<DidConfig>) => clientFor(edge).dids.put(DID, { trunk_id: 'main', ...config });
    expect((await put({ fallback_clip_id: 'busy', offer_url: 'https://voice.example.com/hooks/offers' })).value.trunk_id).toBe('main');
    expect(await refusal(put({ fallback_clip_id: 'other' }))).toEqual([400, 'invalid_request', 'fallback_clip_id', 'unknown_clip']);
    for (const url of ['http://voice.example.com/hooks', 'https://voice.example.com/hooks2', 'https://voice.example.com/hooks/../x', 'https://other.example.com/hooks']) {
      expect(await refusal(put({ offer_url: url }))).toEqual([422, 'url_not_allowed', 'offer_url']);
    }
  });

  const badCalls: [Partial<Record<keyof CallCreateRequest, unknown>>, unknown[]][] = [
    [{ to: '918055500002' }, [400, 'invalid_request', 'to', 'pattern']],
    [{ stream_params: { a: 1 } }, [400, 'invalid_request', 'stream_params.a', 'type']],
    [{ ring_timeout_s: 1 }, [400, 'invalid_request', 'ring_timeout_s', 'minimum']],
    [{ stream_url: 'https://voice.example.com/media' }, [400, 'invalid_request', 'stream_url', 'pattern']],
    [{ to: '+441632960000' }, [403, 'destination_not_allowed']],
    [{ from: '+441632960000' }, [400, 'invalid_request', 'from', 'caller_id_not_allowed']],
    [{ to: '+910441632960' }, [400, 'invalid_request', 'to', 'number_not_dialable_on_trunk']],
  ];
  it.each(badCalls)('a dial with %o', async (change, expected) => {
    const edge = new FakeEdge();
    edge.setTrunk('main', trunk({ number_format: 'national_0', allowed_prefixes: ['+91'], allowed_caller_ids: ['+91'] }));
    const request = { to: '+918055500002', from: DID, trunk_id: 'main', stream_url: STREAM, ...change } as CallCreateRequest;
    expect(await refusal(clientFor(edge).calls.create(request))).toEqual(expected);
    expect(edge.callIds).toEqual([]);
  });

  it('knows every word that the schemas use', () => {
    const everything = { register: {}, auth: {}, options: {}, codecs: [1], allowed_prefixes: ['x'], stream_params: { a: 1 }, callback_urls: { default: 'x' } };
    for (const schema of Object.values(requestSchemas)) expect(() => violations(schema, everything)).not.toThrow();
    expect(() => violations({ const: 1 }, 1)).toThrow('const');
  });
});
