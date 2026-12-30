// What the SDK does to text before it may reach an error or a log line. Phone numbers are
// personal data; stream URLs carry the application's tokens.

const TWO_DIGIT_COUNTRY_CODES = new Set(
  (
    '20 27 30 31 32 33 34 36 39 40 41 43 44 45 46 47 48 49 51 52 53 54 55 56 57 58 60 61 62 63 64 ' +
    '65 66 81 82 84 86 90 91 92 93 94 95 98'
  ).split(' '),
);

/**
 * Hides a phone number the way the edge does on its traces (ADR 0036): country code and the last
 * two digits stay, for example `+918045671234` becomes `+91***34`. Anything that is not a number
 * becomes `***`.
 */
export function maskNumber(value: string): string {
  const digits = value.startsWith('+') ? value.slice(1) : value;
  if (!/^[1-9][0-9]{6,14}$/.test(digits)) return '***';
  let codeLength = 3;
  if (digits.startsWith('1') || digits.startsWith('7')) codeLength = 1;
  else if (TWO_DIGIT_COUNTRY_CODES.has(digits.slice(0, 2))) codeLength = 2;
  const country = digits.slice(0, codeLength);
  const tail = digits.length - codeLength - 2 >= 4 ? digits.slice(-2) : '';
  return `+${country}***${tail}`;
}

/** Hides URLs, credentials in front of a host (`user:password@`) and phone numbers inside a longer text. */
export function redactText(text: string): string {
  return text
    .replace(/[a-z][a-z0-9+.-]*:\/\/[^\s"']*/gi, '[url]')
    .replace(/[^\s"']+@(?=[^\s"'@])/g, '[hidden]@')
    .replace(/(?:\+|%2B)[0-9]{7,15}/gi, (n) => maskNumber(n.replace(/^%2B/i, '+')));
}

/** The same for every string in a JSON value (the `details` of an API error). */
export function redactJson(value: unknown, depth = 0): unknown {
  if (typeof value === 'string') return redactText(value);
  if (value === null || typeof value !== 'object') return value;
  if (depth >= 5) return '[nested]';
  if (Array.isArray(value)) return value.map((v) => redactJson(v, depth + 1));
  return Object.fromEntries(Object.entries(value).map(([k, v]) => [redactText(k), redactJson(v, depth + 1)]));
}
