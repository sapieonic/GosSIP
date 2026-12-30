import { existsSync, readdirSync, readFileSync } from 'node:fs';
import { describe, expect, it } from 'vitest';
import { survivesARestart } from '../examples/testing.js';
import { trunk } from './support.js';

const root = `${import.meta.dirname}/..`;
const read = (file: string) => readFileSync(`${root}/${file}`, 'utf8');

describe('README.md', () => {
  it('has the examples as they are compiled and tested', () => {
    const blocks = [...read('README.md').matchAll(/^```ts\n(.*?)^```$/gms)].map((m) => m[1]);
    const examples = readdirSync(`${root}/examples`).map((file) => read(`examples/${file}`));
    expect(blocks.sort()).toEqual(examples.sort());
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
