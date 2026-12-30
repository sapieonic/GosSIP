// Says whether the version in package.json still has to be published: `publish=true` or `publish=false`,
// in the form of a GitHub Actions output. Used by the job sdk-package in .github/workflows/ci.yml.
import { readFileSync } from 'node:fs';
import { pathToFileURL } from 'node:url';

/**
 * Asks for the one version, not for the package: npm answers for a package later than for its versions while it is new.
 * Throws when the registry gives no clear answer, so that an outage is never read as "not published". A 404 has to repeat;
 * if it is wrong all the same, npm refuses the second publish of a version.
 *
 * @param {{ name: string, version: string }} manifest
 * @param {{ fetch?: typeof globalThis.fetch, attempts?: number, delayMs?: number }} [options]
 * @returns {Promise<{ publish: boolean, reason: string }>}
 */
export async function releaseCheck({ name, version }, { fetch = globalThis.fetch, attempts = 4, delayMs = 3_000 } = {}) {
  const url = `https://registry.npmjs.org/${name.replace('/', '%2f')}/${version}`;
  let problem = '';
  let missing = 0;
  for (let attempt = 1; attempt <= attempts; attempt++) {
    if (attempt > 1) await new Promise((resolve) => setTimeout(resolve, delayMs));
    try {
      const response = await fetch(url, { headers: { 'cache-control': 'no-cache' }, signal: AbortSignal.timeout(15_000) });
      if (response.ok) {
        const found = /** @type {{ version?: unknown } | null} */ (await response.json());
        if (found?.version === version) return { publish: false, reason: `${name}@${version} is already on npm` };
        problem = 'an answer without the version';
      } else {
        problem = `status ${response.status}`;
        if (response.status === 404) missing++;
      }
    } catch (error) {
      problem = String(error);
    }
  }
  if (missing === attempts) return { publish: true, reason: `${name}@${version} is not on npm yet` };
  throw new Error(`the npm registry gave no usable answer for ${name}@${version}: ${problem}`);
}

/** The line for GITHUB_OUTPUT. ci.yml reads `publish` and compares it with 'true'. */
export const outputLine = (/** @type {{ publish: boolean }} */ { publish }) => `publish=${publish}`;

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const manifest = JSON.parse(readFileSync(new URL('../package.json', import.meta.url), 'utf8'));
  const result = await releaseCheck(manifest);
  console.error(process.env['GITHUB_ACTIONS'] ? `::notice title=SDK release::${result.reason}` : result.reason);
  console.log(outputLine(result));
}
