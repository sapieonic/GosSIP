import { defineConfig } from 'vitest/config';

// The SDK against the real edge and the simulated trunk, as processes on loopback. Needs the Go
// toolchain; the first run compiles both programs.
export default defineConfig({
  // The example imports the package by its name, as an application does.
  resolve: {
    alias: [
      { find: '@magick-comms/gossip-sdk/testing', replacement: `${import.meta.dirname}/src/testing/index.ts` },
      { find: '@magick-comms/gossip-sdk', replacement: `${import.meta.dirname}/src/index.ts` },
    ],
  },
  test: {
    include: ['test/e2e/**/*.test.ts'],
    globalSetup: ['test/e2e/build.ts'],
    // Both files start an edge with its own port range; one at a time keeps small machines quiet.
    fileParallelism: false,
    testTimeout: 60_000,
    hookTimeout: 60_000,
  },
});
