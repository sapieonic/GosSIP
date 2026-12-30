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
