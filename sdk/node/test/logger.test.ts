import { describe, expect, it } from 'vitest';
import { noopLogger } from '../src/logger.js';

describe('noopLogger', () => {
  it('accepts every level and returns nothing', () => {
    for (const level of ['debug', 'info', 'warn', 'error'] as const) {
      expect(noopLogger[level]({ any: 'field' }, 'message')).toBeUndefined();
    }
  });
});
