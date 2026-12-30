import { readFileSync } from 'node:fs';
import { expect, it } from 'vitest';
import { SDK_VERSION } from '../src/index.js';

const manifest = JSON.parse(readFileSync(new URL('../package.json', import.meta.url), 'utf8')) as Record<string, unknown>;

it('SDK_VERSION is the version of the package', () => expect(SDK_VERSION).toBe(manifest['version']));
it('has no runtime dependency', () => expect(manifest).not.toHaveProperty('dependencies'));
