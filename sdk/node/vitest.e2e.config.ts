import { defineConfig } from 'vitest/config';

// The SDK against the real edge and the simulated trunk, as processes on loopback. Needs the Go
// toolchain; the first run compiles both programs.
export default defineConfig({
  test: {
    include: ['test/e2e/**/*.test.ts'],
    globalSetup: ['test/e2e/build.ts'],
    // Both files start an edge with its own port range; one at a time keeps small machines quiet.
    fileParallelism: false,
    testTimeout: 60_000,
    hookTimeout: 60_000,
  },
});
