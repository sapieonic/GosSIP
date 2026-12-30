import { existsSync, readdirSync, readFileSync } from 'node:fs';
import { describe, expect, it } from 'vitest';
import { survivesARestart } from '../examples/testing.js';
import { trunk } from './support.js';

const root = `${import.meta.dirname}/..`;
const read = (file: string) => readFileSync(`${root}/${file}`, 'utf8');

describe('README.md', () => {
  it('has the examples as they are compiled and tested, or points at them', () => {
    const blocks = [...read('README.md').matchAll(/^```ts\n(.*?)^```$/gms)].map((m) => m[1]);
    const rest = readdirSync(`${root}/examples`).filter((file) => !blocks.includes(read(`examples/${file}`)));
    expect(rest).toEqual(['fastify.ts', 'local.mjs']);
    for (const file of rest) expect(read('README.md')).toContain(`(examples/${file})`);
    expect(blocks).toHaveLength(readdirSync(`${root}/examples`).length - rest.length);
  });

  it('works without the repository around it: a link out of the package is absolute, and leads somewhere', () => {
    const { files } = JSON.parse(read('package.json')) as { files: string[] };
    const targets = [...read('README.md').matchAll(/\]\(([^)#]+)/g)].map((m) => m[1]!);
    const repository = 'https://github.com/sapieonic/GosSIP/blob/main/';
    const inside = targets.filter((target) => !target.startsWith('https:'));
    expect(inside.filter((target) => !files.includes(target.split('/')[0]!))).toEqual([]);
    const outside = targets.filter((target) => target.startsWith(repository)).map((target) => target.slice(repository.length));
    expect(outside.length).toBeGreaterThan(0);
    expect(outside.filter((path) => !existsSync(`${root}/../../${path}`))).toEqual([]);
  });

  it.each(['README.md', 'docs/media.md'])('%s links to files that exist', (file) => {
    const targets = [...read(file).matchAll(/\]\((?!https?:|#)([^)#]+)/g)].map((m) => m[1]!);
    expect(targets.length).toBeGreaterThan(0);
    const base = new URL(file, `file://${root}/`);
    expect(targets.filter((target) => !existsSync(new URL(target, base)))).toEqual([]);
  });
});

it('the testing example does what it says', async () => {
  expect(await survivesARestart(async () => ({ trunks: [{ id: 'main', config: trunk() }] }))).toEqual(['main']);
});
