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
