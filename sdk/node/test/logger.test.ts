import { expect, it, vi } from 'vitest';
import type { Logger } from '../src/index.js';
import { guarded, noopLogger } from '../src/logger.js';

it('without a logger nothing is logged', () => {
  expect(() => guarded(undefined).info({ trunk_id: 'main' }, 'synced')).not.toThrow();
  expect(noopLogger.info({}, 'x')).toBeUndefined();
});

it('passes lines on, with the logger as `this`', () => {
  const lines: unknown[] = [];
  class Own implements Logger {
    readonly out = lines;
    debug(): void {}
    info(...args: unknown[]): void {
      this.out.push(args);
    }
    warn(): void {}
    error(): void {}
  }
  guarded(new Own()).info({ a: 1 }, 'm');
  expect(lines).toEqual([[{ a: 1 }, 'm']]);
});

it('survives a logger that throws or rejects', async () => {
  const boom = vi.fn(() => {
    throw new Error('disk full');
  });
  const late = vi.fn(() => Promise.reject(new Error('disk full')));
  const logger = guarded({ debug: boom, info: late, warn: boom, error: boom } as unknown as Logger);
  logger.debug({}, 'm');
  logger.info({}, 'm');
  // An unhandled rejection would fail the test run here.
  await new Promise((resolve) => setImmediate(resolve));
  expect(boom).toHaveBeenCalledTimes(1);
  expect(late).toHaveBeenCalledTimes(1);
});
