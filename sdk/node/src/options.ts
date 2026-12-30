/** The longest wait a Node.js timer can hold. A longer one, or NaN, fires at once instead. */
export const MAX_WAIT_MS = 2 ** 31 - 1;

export interface NumberRange {
  /** Default 1. */
  min?: number;
  /** Default {@link MAX_WAIT_MS}. */
  max?: number;
  integer?: boolean;
}

/**
 * What is wrong with a numeric option, or `undefined`. `Number(process.env.X)` of a variable that is
 * not set is NaN, and every comparison with NaN is false: a limit silently becomes no limit.
 */
export function numberProblem(value: unknown, { min = 1, max = MAX_WAIT_MS, integer = false }: NumberRange = {}): string | undefined {
  const fits = typeof value === 'number' && value >= min && value <= max && (!integer || Number.isInteger(value));
  return fits ? undefined : `must be a ${integer ? 'whole ' : ''}number from ${min} to ${max}`;
}

/** The value, or a RangeError that names the option and never shows the value. */
export function checkNumber(where: string, name: string, value: number, range?: NumberRange): number {
  const problem = numberProblem(value, range);
  if (problem) throw new RangeError(`${where}: ${name} ${problem}`);
  return value;
}
