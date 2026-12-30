/** Called for an event. A returned promise is watched, so an async listener cannot fail unseen. */
export type Listener<T> = (event: T) => unknown;

interface Entry {
  readonly listener: Listener<never>;
  readonly once: boolean;
}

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
  readonly #listeners = new Map<keyof Events, ReadonlyArray<Entry>>();
  readonly #failed = new Set<string>();

  /** Adds a listener. Returns a function that removes it again. */
  on<K extends keyof Events>(event: K, listener: Listener<Events[K]>): () => void {
    return this.#add(event, { listener: listener as Listener<never>, once: false });
  }

  /** Adds a listener for the next event only. Returns a function that removes it again. */
  once<K extends keyof Events>(event: K, listener: Listener<Events[K]>): () => void {
    return this.#add(event, { listener: listener as Listener<never>, once: true });
  }

  /** Removes a listener, whether it was added with `on` or with `once`. */
  off<K extends keyof Events>(event: K, listener: Listener<Events[K]>): void {
    const entry = this.#listeners.get(event)?.find((e) => e.listener === (listener as Listener<never>));
    if (entry) this.#remove(event, entry);
  }

  #add(event: keyof Events, entry: Entry): () => void {
    this.#listeners.set(event, [...(this.#listeners.get(event) ?? []), entry]);
    return () => this.#remove(event, entry);
  }

  #remove(event: keyof Events, entry: Entry): void {
    this.#listeners.set(event, (this.#listeners.get(event) ?? []).filter((e) => e !== entry));
  }

  protected emit<K extends keyof Events>(event: K, value: Events[K]): void {
    for (const entry of this.#listeners.get(event) ?? []) {
      if (entry.once) this.#remove(event, entry);
      try {
        const result = (entry.listener as Listener<Events[K]>)(value);
        if (isThenable(result)) {
          result.then(undefined, (err: unknown) => this.onListenerError(String(event), err));
        }
      } catch (err) {
        this.onListenerError(String(event), err);
      }
    }
  }

  /**
   * Whether no listener for `event` has failed before. For logging: a listener for audio that fails
   * once will fail 50 times a second, and that must not fill the log.
   */
  protected isFirstFailure(event: string): boolean {
    if (this.#failed.has(event)) return false;
    this.#failed.add(event);
    return true;
  }

  /** Told about every listener failure. It must not throw. */
  protected abstract onListenerError(event: string, err: unknown): void;
}

function isThenable(value: unknown): value is PromiseLike<unknown> {
  return typeof value === 'object' && value !== null && typeof (value as { then?: unknown }).then === 'function';
}
