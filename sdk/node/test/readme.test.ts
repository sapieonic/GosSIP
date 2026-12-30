import { existsSync, readdirSync, readFileSync } from 'node:fs';
import { posix } from 'node:path';
import { describe, expect, it } from 'vitest';
import { survivesARestart } from '../examples/testing.js';
import { trunk } from './support.js';

const root = `${import.meta.dirname}/..`;
const read = (file: string) => readFileSync(`${root}/${file}`, 'utf8');

/** As GitHub makes them. */
const anchors = (file: string) => [...read(file).matchAll(/^#+ (.*)$/gm)].map((m) => m[1]!.toLowerCase().replace(/[^\w -]/g, '').replaceAll(' ', '-'));

describe('README.md', () => {
  it('points at sections that exist', () => {
    const links = [...read('README.md').matchAll(/\]\((docs\/media\.md|)#([^)]+)\)/g)];
    expect(links.length).toBeGreaterThan(3);
    expect(links.filter((m) => !anchors(m[1] || 'README.md').includes(m[2]!)).map((m) => m[0])).toEqual([]);
  });

  it('has the examples as they are compiled and tested, or points at them', () => {
    const blocks = [...read('README.md').matchAll(/^```ts\n(.*?)^```$/gms)].map((m) => m[1]);
    const rest = readdirSync(`${root}/examples`).filter((file) => !blocks.includes(read(`examples/${file}`)));
    expect(rest).toEqual(['fastify.ts', 'local.mjs']);
    for (const file of rest) expect(read('README.md')).toContain(`(examples/${file})`);
    expect(blocks).toHaveLength(readdirSync(`${root}/examples`).length - rest.length);
  });

  it.each(['README.md', 'docs/media.md'])('%s works without the repository around it: a link out of the package is absolute, and leads somewhere', (file) => {
    const { files } = JSON.parse(read('package.json')) as { files: string[] };
    const targets = [...read(file).matchAll(/\]\(([^)#]+)/g)].map((m) => m[1]!);
    const repository = 'https://github.com/sapieonic/GosSIP/blob/main/';
    const inside = targets.filter((target) => !target.startsWith('https:'));
    const inPackage = (target: string) => posix.normalize(posix.join(posix.dirname(file), target)).split('/')[0]!;
    expect(inside.filter((target) => !files.includes(inPackage(target)))).toEqual([]);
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
