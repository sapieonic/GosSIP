/** Called for an event. A returned promise is watched, so an async listener cannot fail unseen. */
export type Listener<T> = (event: T) => unknown;

/**
 * A small typed event emitter for code on the audio path. It differs from Node's EventEmitter
 * where that one would let one listener end a call, or the process:
 *
 * - a listener that throws, or returns a promise that rejects, is reported through
 *   {@link SafeEmitter.onListenerError}; the other listeners still run;
 * - `error` is an ordinary event: emitting it with no listener does not throw.
 */
export abstract class SafeEmitter<Events extends object> {
  // Arrays are replaced, never changed, so a listener may subscribe or unsubscribe during a
  // dispatch without a copy being made for every audio frame.
  readonly #listeners = new Map<keyof Events, ReadonlyArray<Listener<never>>>();

  /** Adds a listener. Returns a function that removes it again. */
  on<K extends keyof Events>(event: K, listener: Listener<Events[K]>): () => void {
    this.#listeners.set(event, [...(this.#listeners.get(event) ?? []), listener as Listener<never>]);
    return () => this.off(event, listener);
  }

  /** Adds a listener for the next event only. Returns a function that removes it again. */
  once<K extends keyof Events>(event: K, listener: Listener<Events[K]>): () => void {
    const remove = this.on(event, (value) => {
      remove();
      return listener(value);
    });
    return remove;
  }

  off<K extends keyof Events>(event: K, listener: Listener<Events[K]>): void {
    const current = this.#listeners.get(event);
    const index = current?.indexOf(listener as Listener<never>) ?? -1;
    if (current && index >= 0) {
      this.#listeners.set(event, [...current.slice(0, index), ...current.slice(index + 1)]);
    }
  }

  protected emit<K extends keyof Events>(event: K, value: Events[K]): void {
    for (const listener of this.#listeners.get(event) ?? []) {
      try {
        const result = (listener as Listener<Events[K]>)(value);
        if (isThenable(result)) {
          result.then(undefined, (err: unknown) => this.onListenerError(String(event), err));
        }
      } catch (err) {
        this.onListenerError(String(event), err);
      }
    }
  }

  /** Told about every listener failure. It must not throw. */
  protected abstract onListenerError(event: string, err: unknown): void;
}

function isThenable(value: unknown): value is PromiseLike<unknown> {
  return typeof value === 'object' && value !== null && typeof (value as { then?: unknown }).then === 'function';
}
