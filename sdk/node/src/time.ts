/** Longest wait for a nonce or event store that hangs, such as a Redis that is frozen or fails over. */
export const DEFAULT_STORE_TIMEOUT_MS = 1_500;

/**
 * Milliseconds on a clock that nobody can set. Everything that waits is measured with it: with the
 * wall clock, a correction of an hour would put off a retry by an hour, or do all of them at once.
 */
export function monotonicMs(): number {
  return performance.now();
}

/**
 * Waits, or returns early (without an error) when the signal aborts. The timer keeps the process up:
 * the caller awaits it, and a process that ends there never learns what it was waiting for.
 */
export function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    if (signal?.aborted) return resolve();
    const done = () => {
      clearTimeout(timer);
      signal?.removeEventListener('abort', done);
      resolve();
    };
    const timer = setTimeout(done, ms);
    signal?.addEventListener('abort', done, { once: true });
  });
}

/** The result, or an error after `ms` or when the signal aborts. The work itself goes on; nobody waits for it. */
export function within<T>(work: Promise<T>, ms: number, signal?: AbortSignal): Promise<T> {
  let timer: NodeJS.Timeout | undefined;
  let abort = () => {};
  const over = new Promise<never>((_resolve, reject) => {
    abort = () => reject(new Error('aborted'));
    if (signal?.aborted) abort();
    signal?.addEventListener('abort', abort, { once: true });
    timer = setTimeout(() => reject(new Error(`no answer within ${ms} ms`)), ms);
    timer.unref?.();
  });
  return Promise.race([work, over]).finally(() => {
    clearTimeout(timer);
    signal?.removeEventListener('abort', abort);
  });
}
