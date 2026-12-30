/**
 * The logger the SDK writes to, if the application gives it one. The call shape is the one pino
 * uses (fields first, then the message), so a pino logger fits as it is.
 *
 * The SDK never passes tokens, passwords, stream URLs or full phone numbers to it.
 */
export interface Logger {
  debug(fields: LogFields, message: string): void;
  info(fields: LogFields, message: string): void;
  warn(fields: LogFields, message: string): void;
  error(fields: LogFields, message: string): void;
}

export type LogFields = Record<string, unknown>;

/** Used when the application passes no logger. */
export const noopLogger: Logger = {
  debug: () => {},
  info: () => {},
  warn: () => {},
  error: () => {},
};

/**
 * A logger that cannot disturb its caller. Logging happens in the middle of requests and sync runs;
 * a logger that throws there, or rejects, must not turn a dialled call into an error.
 */
export function guarded(logger: Logger | undefined): Logger {
  if (!logger) return noopLogger;
  const at = (level: keyof Logger) => (fields: LogFields, message: string) => {
    try {
      const result: unknown = logger[level](fields, message);
      if (result instanceof Promise) result.catch(() => {});
    } catch {
      // There is nowhere left to report it.
    }
  };
  return { debug: at('debug'), info: at('info'), warn: at('warn'), error: at('error') };
}
