// Says whether the version in package.json still has to be published: `publish=true` or `publish=false`,
// in the form of a GitHub Actions output. Used by the job sdk-package in .github/workflows/ci.yml.
import { readFileSync } from 'node:fs';
import { pathToFileURL } from 'node:url';

/**
 * Throws when the registry gives no clear answer, so that an outage is never read as "not published".
 *
 * @param {{ name: string, version: string }} manifest
 * @param {{ fetch?: typeof globalThis.fetch, attempts?: number, delayMs?: number }} [options]
 * @returns {Promise<{ publish: boolean, reason: string }>}
 */
export async function releaseCheck({ name, version }, { fetch = globalThis.fetch, attempts = 4, delayMs = 3_000 } = {}) {
  const url = `https://registry.npmjs.org/${name.replace('/', '%2f')}`;
  let problem = '';
  for (let attempt = 1; attempt <= attempts; attempt++) {
    if (attempt > 1) await new Promise((resolve) => setTimeout(resolve, delayMs));
    try {
      const response = await fetch(url, { headers: { 'cache-control': 'no-cache' }, signal: AbortSignal.timeout(15_000) });
      if (response.status === 404) {
        // npm trusts a workflow only for a package that exists, so the job could not publish it anyway.
        return { publish: false, reason: `${name} is not on npm yet: do the one-time setup in sdk/node/README.md, "Releasing"` };
      }
      if (response.ok) {
        const { versions } = /** @type {{ versions?: Record<string, unknown> }} */ (await response.json());
        if (versions && typeof versions === 'object') {
          return Object.hasOwn(versions, version)
            ? { publish: false, reason: `${name}@${version} is already on npm` }
            : { publish: true, reason: `${name}@${version} is not on npm yet` };
        }
        problem = 'an answer without versions';
      } else {
        problem = `status ${response.status}`;
      }
    } catch (error) {
      problem = String(error);
    }
  }
  throw new Error(`the npm registry gave no usable answer for ${name}: ${problem}`);
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const manifest = JSON.parse(readFileSync(new URL('../package.json', import.meta.url), 'utf8'));
  const { publish, reason } = await releaseCheck(manifest);
  console.error(process.env['GITHUB_ACTIONS'] ? `::notice title=SDK release::${reason}` : reason);
  console.log(`publish=${publish}`);
}
