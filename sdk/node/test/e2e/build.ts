import { execFileSync } from 'node:child_process';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import type { TestProject } from 'vitest/node';

declare module 'vitest' {
  export interface ProvidedContext {
    /** Directory with the programs `gossip` and `gossip-simtrunk`. */
    bin: string;
  }
}

/** Builds the edge and the simulated trunk from this repository, once per run. */
export default function setup(project: TestProject): () => void {
  const bin = mkdtempSync(join(tmpdir(), 'gossip-sdk-e2e-bin-'));
  const repo = join(import.meta.dirname, '../../../..');
  execFileSync('go', ['build', '-o', bin, './cmd/gossip', './test/simtrunk/cmd/gossip-simtrunk'], { cwd: repo, stdio: 'inherit' });
  project.provide('bin', bin);
  return () => rmSync(bin, { recursive: true, force: true });
}
