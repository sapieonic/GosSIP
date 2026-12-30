// The script of "Try it locally" in the README, as a process with the built package.
import { execFile, execFileSync } from 'node:child_process';
import { join } from 'node:path';
import { promisify } from 'node:util';
import { afterAll, beforeAll, expect, it } from 'vitest';
import { freePort } from '../support.js';
import { CONSUMER, RealEdge, SECRET, SimTrunk, TOKEN } from './harness.js';

const root = join(import.meta.dirname, '../..');
let edge: RealEdge;
let trunk: SimTrunk;
let port = 0;
beforeAll(async () => {
  execFileSync(process.execPath, [join(root, 'scripts/build.mjs')], { stdio: 'inherit' });
  port = await freePort();
  edge = await RealEdge.prepare(`127.0.0.1:${port}`, '15300-15399');
  await edge.start();
  trunk = await SimTrunk.start(edge.sip);
});
afterAll(async () => {
  await trunk?.stop();
  await edge?.dispose();
});

it('places a call, before and after a restart of the edge', async () => {
  const env = { PATH: process.env['PATH'], GOSSIP_URL: edge.control, GOSSIP_CONSUMER: CONSUMER, GOSSIP_TOKEN: TOKEN, GOSSIP_SECRET: SECRET, TRUNK_PORT: String(trunk.port), PORT: String(port) };
  for (let run = 0; run < 2; run++) {
    const { stdout } = await promisify(execFile)(process.execPath, [join(root, 'examples/local.mjs')], { env, timeout: 30_000 });
    expect(stdout).toMatch(/^sync: complete 1 pushed\n[^]*^call: call_[0-9A-Z]{26}\n[^]*^callback: hangup completed, talked for \d s$/m);
    expect(stdout).toMatch(/^media: 1\d\d frames of 20 ms$/m);
    await edge.crash();
    await edge.start();
  }
});
