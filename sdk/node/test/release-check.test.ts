import { expect, it, vi } from 'vitest';
import { releaseCheck } from '../scripts/release-check.mjs';

const manifest = { name: '@scope/pkg', version: '1.2.0' };
const answers = (...list: Array<Response | Error>) => {
  const fetch = vi.fn<typeof globalThis.fetch>();
  for (const answer of list) answer instanceof Error ? fetch.mockRejectedValueOnce(answer) : fetch.mockResolvedValueOnce(answer);
  return fetch;
};
const check = (fetch: typeof globalThis.fetch) => releaseCheck(manifest, { fetch, attempts: 3, delayMs: 0 });
const versions = (...list: string[]) => Response.json({ versions: Object.fromEntries(list.map((v) => [v, {}])) });

it('publishes a version that npm does not have', async () => {
  const fetch = answers(versions('0.0.0-stage', '1.1.0'));
  expect(await check(fetch)).toMatchObject({ publish: true });
  expect(fetch.mock.calls[0]?.[0]).toBe('https://registry.npmjs.org/@scope%2fpkg');
});

it('does not publish a version twice', async () => {
  expect(await check(answers(versions('1.1.0', '1.2.0')))).toMatchObject({ publish: false });
});

it('does not try before the package exists, and points to the setup', async () => {
  const result = await check(answers(new Response('{}', { status: 404 })));
  expect(result.publish).toBe(false);
  expect(result.reason).toContain('one-time setup');
});

it('asks again after an outage', async () => {
  const fetch = answers(new Error('reset'), new Response('', { status: 503 }), versions('1.1.0'));
  expect(await check(fetch)).toMatchObject({ publish: true });
  expect(fetch).toHaveBeenCalledTimes(3);
});

it('fails when the registry never gives a clear answer', async () => {
  const outage = () => new Response('', { status: 503 });
  await expect(check(answers(outage(), outage(), outage()))).rejects.toThrow('status 503');
  await expect(check(answers(Response.json({}), Response.json({}), Response.json({})))).rejects.toThrow('without versions');
});
