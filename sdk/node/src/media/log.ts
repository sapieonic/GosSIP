import { noopLogger, type LogFields, type Logger } from '../logger.js';

/**
 * The application's logger, made safe to call from a socket event. A logger that throws (a full
 * disk, say) would otherwise throw into the WebSocket library, and end the process.
 */
export function safeLogger(logger: Logger | undefined): Logger {
  if (!logger) return noopLogger;
  const guard =
    (level: keyof Logger) =>
    (fields: LogFields, message: string): void => {
      try {
        logger[level](fields, message);
      } catch {
        // There is nowhere left to report it.
      }
    };
  return { debug: guard('debug'), info: guard('info'), warn: guard('warn'), error: guard('error') };
}
