import { defineConfig } from 'vitest/config';

export default defineConfig({
  test: {
    include: ['test/**/*.test.ts'],
    // The end-to-end suite needs the Go toolchain and has its own script.
    exclude: ['test/e2e/**', 'node_modules/**'],
  },
});
