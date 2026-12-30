import { readFileSync } from 'node:fs';
import { expect, it, vi } from 'vitest';
import { outputLine, releaseCheck } from '../scripts/release-check.mjs';

const manifest = { name: '@scope/pkg', version: '1.2.0' };
const answers = (...list: Array<Response | Error>) => {
  const fetch = vi.fn<typeof globalThis.fetch>();
  for (const answer of list) answer instanceof Error ? fetch.mockRejectedValueOnce(answer) : fetch.mockResolvedValueOnce(answer);
  return fetch;
};
const check = (fetch: typeof globalThis.fetch) => releaseCheck(manifest, { fetch, attempts: 3, delayMs: 0 });
const notFound = () => new Response('{}', { status: 404 });
const found = (version: string) => Response.json({ version });
const outage = () => new Response('', { status: 503 });

it('publishes a version that npm does not have', async () => {
  const fetch = answers(notFound(), notFound(), notFound());
  expect(await check(fetch)).toMatchObject({ publish: true });
  expect(fetch.mock.calls[0]?.[0]).toBe('https://registry.npmjs.org/@scope%2fpkg/1.2.0');
});

it('does not publish a version twice', async () => {
  expect(await check(answers(found('1.2.0')))).toMatchObject({ publish: false });
});

it('does not take one stray 404 for a missing version', async () => {
  expect(await check(answers(notFound(), found('1.2.0')))).toMatchObject({ publish: false });
  await expect(check(answers(notFound(), notFound(), outage()))).rejects.toThrow('status 503');
});

it('writes the output that ci.yml reads', () => {
  expect([outputLine({ publish: true }), outputLine({ publish: false })]).toEqual(['publish=true', 'publish=false']);
  const workflow = readFileSync(new URL('../../../.github/workflows/ci.yml', import.meta.url), 'utf8');
  expect(workflow).toContain("needs.sdk-package.outputs.publish == 'true'");
  expect(workflow).toContain('publish: ${{ steps.check.outputs.publish }}');
});

it('asks again after an outage', async () => {
  const fetch = answers(new Error('reset'), outage(), found('1.2.0'));
  expect(await check(fetch)).toMatchObject({ publish: false });
  expect(fetch).toHaveBeenCalledTimes(3);
});

it('fails when the registry never gives a clear answer', async () => {
  await expect(check(answers(outage(), outage(), outage()))).rejects.toThrow('status 503');
  await expect(check(answers(Response.json({}), Response.json(null), Response.json({})))).rejects.toThrow('without the version');
});
