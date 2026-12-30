import { defineConfig } from 'vitest/config';

export default defineConfig({
  // The example imports the package by its name, as an application does.
  resolve: {
    alias: [
      { find: '@magick-comms/gossip-sdk/testing', replacement: `${import.meta.dirname}/src/testing/index.ts` },
      { find: '@magick-comms/gossip-sdk', replacement: `${import.meta.dirname}/src/index.ts` },
    ],
  },
  test: {
    include: ['test/**/*.test.ts'],
    // The end-to-end suite needs the Go toolchain and has its own script.
    exclude: ['test/e2e/**', 'node_modules/**'],
  },
});
