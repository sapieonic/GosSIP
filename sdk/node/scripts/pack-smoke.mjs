// Installs the packed tarball into an empty project and uses it the way an application does: with
// import, with require, and from TypeScript in both module systems. Catches what the unit tests
// cannot see: a file missing from the package, a wrong exports map, types that do not resolve.
import { execFileSync } from 'node:child_process';
import { mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';

const root = join(dirname(fileURLToPath(import.meta.url)), '..');
const require = createRequire(import.meta.url);
const tsc = require.resolve('typescript/bin/tsc');
const typeRoots = [join(root, 'node_modules/@types')];
const project = mkdtempSync(join(tmpdir(), 'gossip-sdk-pack-'));
const run = (command, args, cwd = project) => execFileSync(command, args, { cwd, stdio: ['ignore', 'pipe', 'inherit'] }).toString();
const write = (file, text) => writeFileSync(join(project, file), text);

const checks = `
if (typeof sdk.TrunkSync !== 'function' || typeof sdk.MediaCallRegistry !== 'function') throw new Error('exports are missing');
const edge = new testing.FakeEdge();
const client = new sdk.GossipClient({ baseUrl: 'http://edge.example.com', token: edge.token, fetch: edge.fetch });
const sync = new sdk.TrunkSync({ client, consumer: edge.consumer, source: async () => ({ trunks: [] }) });
sync.start();
sync.requestSync().then(async (report) => {
  if (report.outcome !== 'complete' || report.bootId !== edge.bootId) throw new Error(JSON.stringify(report));
  await sync.stop();
  console.log('ok');
});
`;
const typed = `
import { GossipClient, TrunkSync, type GossipCallback, type SyncReport, type TrunkSourceData } from '@magick-comms/gossip-sdk';
import { FakeEdge } from '@magick-comms/gossip-sdk/testing';

const edge = new FakeEdge();
const client = new GossipClient({ baseUrl: 'http://edge.example.com', token: edge.token, fetch: edge.fetch });
const data: TrunkSourceData = { trunks: [] };
export const sync = new TrunkSync({ client, consumer: 'voice-core', source: async () => data });
export const report: Promise<SyncReport> = sync.requestSync();
export const bootId = (event: GossipCallback): string | undefined => (event.event === 'edge-started' ? event.boot_id : undefined);
// @ts-expect-error the types are real, not any
export const wrong: number = client.bootId;
`;

try {
  // As from a fresh checkout: `npm pack` itself has to build.
  rmSync(join(root, 'dist'), { recursive: true, force: true });
  run('npm', ['pack', '--silent', '--pack-destination', project], root);
  const tarball = readdirSync(project).find((f) => f.endsWith('.tgz'));
  write('package.json', '{ "name": "smoke", "private": true }\n');
  run('npm', ['install', '--silent', '--no-audit', '--no-fund', '--offline', `./${tarball}`]);

  const installed = join(project, 'node_modules/@magick-comms/gossip-sdk');
  const { dependencies } = JSON.parse(readFileSync(join(installed, 'package.json'), 'utf8'));
  if (dependencies) throw new Error('the package has runtime dependencies');
  for (const unwanted of ['src', 'test', 'node_modules']) {
    if (readdirSync(installed).includes(unwanted)) throw new Error(`${unwanted} is in the package`);
  }

  const [name, sub] = ['@magick-comms/gossip-sdk', '@magick-comms/gossip-sdk/testing'];
  write('esm.mjs', `import * as sdk from '${name}';\nimport * as testing from '${sub}';\n${checks}`);
  write('cjs.cjs', `const sdk = require('${name}');\nconst testing = require('${sub}');\n${checks}`);
  for (const file of ['esm.mjs', 'cjs.cjs']) {
    if (run(process.execPath, [file]).trim() !== 'ok') throw new Error(`${file} did not finish`);
    console.log(`${file}: ok`);
  }

  // skipLibCheck stays off, so the package's own declarations are checked too.
  const compile = (label, files, options) => {
    mkdirSync(join(project, label), { recursive: true });
    const compilerOptions = { strict: true, noEmit: true, target: 'ES2022', types: ['node'], typeRoots, ...options };
    write(`tsconfig.${label}.json`, JSON.stringify({ compilerOptions, files }));
    run(process.execPath, [tsc, '-p', `tsconfig.${label}.json`]);
    console.log(`types, ${label}: ok`);
  };
  write('typed.mts', typed);
  write('typed.cts', typed);
  write('typed.ts', typed);
  compile('node16', ['typed.mts', 'typed.cts'], { module: 'Node16', moduleResolution: 'Node16' });
  compile('bundler', ['typed.ts'], { module: 'ESNext', moduleResolution: 'Bundler' });
  compile('node10', ['typed.ts'], { module: 'CommonJS', moduleResolution: 'Node10' });
} finally {
  rmSync(project, { recursive: true, force: true });
}
