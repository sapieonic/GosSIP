/**
 * The frames of the media WebSocket (`api/asyncapi.yaml`, `api/schemas/ws-*.json`).
 *
 * The two directions follow different rules. Frames from the edge are *open*: fields and events
 * this version does not know are ignored, so a newer edge keeps working. Frames to the edge are
 * *strict*: the edge drops a frame with an extra field, so the encoders here can only produce the
 * exact shape.
 *
 * Field names are those of the contract (snake_case).
 */

/** The WebSocket sub-protocol the edge offers. Select it when you complete the upgrade. */
export const MEDIA_SUBPROTOCOL = 'gossip.media.v1';

/** A-law, 8000 Hz, mono: 8 bytes for each millisecond. */
export const BYTES_PER_MS = 8;
/** Bytes in one 20 ms audio frame. */
export const FRAME_BYTES = 160;
/** The most audio one frame to the edge may carry: 2 s. */
export const MAX_AUDIO_BYTES = 16_000;
/** The edge keeps at most this much unplayed audio per call, and drops the oldest beyond it. */
export const EDGE_PLAYOUT_MS = 2_000;
/** The longest mark name, in characters (Unicode code points). */
export const MAX_MARK_NAME = 256;
/** A-law silence. */
export const ALAW_SILENCE = 0xd5;

/** First frame on every socket. On a socket that replaces a dropped one, `resumed` is true. */
export interface StartFrame {
  readonly event: 'start';
  readonly sequence: number;
  /** Media time in ms: 0 on a call's first socket, the time reached so far on a resumed one. */
  readonly timestamp: number;
  readonly stream_id: string;
  readonly call_id: string;
  readonly consumer: string;
  readonly direction: 'outbound' | 'inbound';
  readonly from: string;
  readonly to: string;
  readonly did: string | null;
  readonly trunk_id: string;
  readonly client_ref: string | null;
  /** Codec agreed with the trunk. Information only: frames are always A-law. */
  readonly codec: string;
  readonly media_format: {
    readonly encoding: 'audio/x-alaw';
    readonly sample_rate: 8000;
    readonly channels: 1;
    readonly frame_ms: 20;
  };
  readonly stream_params: Readonly<Record<string, string>>;
  readonly record: boolean;
  /** Absent means false. */
  readonly resumed?: boolean;
  /** Set exactly when `resumed` is true: the `stream_id` of the socket that dropped. */
  readonly previous_stream_id?: string;
}

export interface MediaFrame {
  readonly event: 'media';
  readonly sequence: number;
  readonly timestamp: number;
  /** 20 ms (160 bytes) of A-law audio, already decoded from base64. */
  readonly audio: Buffer;
}

export type DtmfDigit =
  '0' | '1' | '2' | '3' | '4' | '5' | '6' | '7' | '8' | '9' | '*' | '#' | 'A' | 'B' | 'C' | 'D';

export interface DtmfFrame {
  readonly event: 'dtmf';
  readonly sequence: number;
  /** Media time in ms at which the digit began. */
  readonly timestamp: number;
  readonly digit: DtmfDigit;
  readonly duration_ms: number;
}

export interface MarkFrame {
  readonly event: 'mark';
  readonly sequence: number;
  readonly timestamp: number;
  readonly name: string;
  /** False: the audio before the mark was played. True: it was dropped. */
  readonly cleared: boolean;
}

export type KnownStopReason =
  | 'remote_hangup'
  | 'consumer_hangup'
  | 'max_duration'
  | 'media_timeout'
  | 'system_shutdown'
  | 'handoff'
  | 'ring_timeout'
  | 'session_expired'
  | 'stream_lost'
  | 'stream_unavailable'
  | 'transport_error'
  | 'media_not_acceptable'
  | 'fallback_played'
  | 'internal_error';

export interface StopFrame {
  readonly event: 'stop';
  readonly sequence: number;
  readonly timestamp: number;
  /**
   * Newer edges may send reasons this version does not know: treat those like
   * `system_shutdown`, and take the outcome from the `hangup` or `inbound-status` callback.
   */
  readonly reason: KnownStopReason | (string & {});
}

export type EdgeFrame = StartFrame | MediaFrame | DtmfFrame | MarkFrame | StopFrame;

export type ParsedFrame =
  | { readonly kind: 'frame'; readonly frame: EdgeFrame }
  /**
   * A well-formed frame with an event this version does not know. Ignore it, but not its sequence
   * number (undefined if it has none).
   */
  | { readonly kind: 'unknown'; readonly sequence: number | undefined }
  /**
   * Not a frame of the contract. `detail` names the field at fault and never holds its value.
   * `event` is set when the frame said which known event it was, and then `sequence` as well if it
   * has a valid one.
   */
  | {
      readonly kind: 'invalid';
      readonly detail: string;
      readonly event?: EdgeFrame['event'];
      readonly sequence?: number | undefined;
    };

const CALL_ID = /^call_[0-9A-HJKMNP-TV-Z]{26}$/;
const STREAM_ID = /^str_[0-9A-HJKMNP-TV-Z]{26}$/;
const DIGIT = /^[0-9*#A-D]$/;
// 160 bytes are always 214 base64 characters and two of padding.
const PAYLOAD = /^[A-Za-z0-9+/]{214}==$/;
const MAX_DTMF_MS = 8191;

type Fields = Record<string, unknown>;

/** Parses one text message from the edge. It never throws, whatever the text is. */
export function parseEdgeFrame(text: string): ParsedFrame {
  let value: unknown;
  try {
    value = JSON.parse(text);
  } catch {
    return { kind: 'invalid', detail: 'not JSON' };
  }
  if (typeof value !== 'object' || value === null || Array.isArray(value)) {
    return { kind: 'invalid', detail: 'not a JSON object' };
  }
  const f = value as Fields;
  switch (f.event) {
    case 'start':
    case 'media':
    case 'dtmf':
    case 'mark':
    case 'stop': {
      const detail = faultIn(f, f.event);
      return detail === undefined
        ? { kind: 'frame', frame: toFrame(f) }
        : { kind: 'invalid', detail, event: f.event, sequence: sequenceOf(f) };
    }
    default:
      return typeof f.event === 'string'
        ? { kind: 'unknown', sequence: sequenceOf(f) }
        : { kind: 'invalid', detail: 'event' };
  }
}

function sequenceOf(f: Fields): number | undefined {
  return isInt(f.sequence, 1) ? (f.sequence as number) : undefined;
}

/** The name of the first field that breaks the contract, or undefined. */
function faultIn(f: Fields, event: EdgeFrame['event']): string | undefined {
  if (!isInt(f.sequence, event === 'start' ? 1 : 2)) return 'sequence';
  if (!isInt(f.timestamp, 0)) return 'timestamp';
  switch (event) {
    case 'start':
      return faultInStart(f);
    case 'media':
      return typeof f.payload === 'string' && PAYLOAD.test(f.payload) ? undefined : 'payload';
    case 'dtmf':
      if (typeof f.digit !== 'string' || !DIGIT.test(f.digit)) return 'digit';
      return isInt(f.duration_ms, 0, MAX_DTMF_MS) ? undefined : 'duration_ms';
    case 'mark':
      if (typeof f.name !== 'string' || !isLength(f.name, 1, MAX_MARK_NAME)) return 'name';
      return typeof f.cleared === 'boolean' ? undefined : 'cleared';
    case 'stop':
      return typeof f.reason === 'string' && f.reason !== '' ? undefined : 'reason';
  }
}

function faultInStart(f: Fields): string | undefined {
  if (f.sequence !== 1) return 'sequence';
  if (typeof f.call_id !== 'string' || !CALL_ID.test(f.call_id)) return 'call_id';
  if (typeof f.stream_id !== 'string' || !STREAM_ID.test(f.stream_id)) return 'stream_id';
  if (f.direction !== 'outbound' && f.direction !== 'inbound') return 'direction';
  for (const name of ['consumer', 'from', 'to', 'trunk_id', 'codec']) {
    if (typeof f[name] !== 'string') return name;
  }
  for (const name of ['did', 'client_ref']) {
    if (typeof f[name] !== 'string' && f[name] !== null) return name;
  }
  // Audio in any other format would be noise to the caller, so this is checked, not assumed.
  const format = f.media_format as Fields | null | undefined;
  if (
    format?.encoding !== 'audio/x-alaw' ||
    format.sample_rate !== 8000 ||
    format.channels !== 1 ||
    format.frame_ms !== 20
  ) {
    return 'media_format';
  }
  const params = f.stream_params;
  if (typeof params !== 'object' || params === null || Array.isArray(params)) return 'stream_params';
  if (Object.values(params).some((v) => typeof v !== 'string')) return 'stream_params';
  if (typeof f.record !== 'boolean') return 'record';
  if (f.resumed !== undefined && typeof f.resumed !== 'boolean') return 'resumed';
  const previous = f.previous_stream_id;
  if (f.resumed === true ? !(typeof previous === 'string' && STREAM_ID.test(previous)) : previous !== undefined) {
    return 'previous_stream_id';
  }
  return undefined;
}

function toFrame(f: Fields): EdgeFrame {
  if (f.event !== 'media') return f as unknown as EdgeFrame;
  return {
    event: 'media',
    sequence: f.sequence as number,
    timestamp: f.timestamp as number,
    audio: Buffer.from(f.payload as string, 'base64'),
  };
}

function isInt(v: unknown, min: number, max = Number.MAX_SAFE_INTEGER): boolean {
  return Number.isInteger(v) && (v as number) >= min && (v as number) <= max;
}

/** Whether `s` has between `min` and `max` code points, which is how JSON Schema counts. */
function isLength(s: string, min: number, max: number): boolean {
  // A code point is one or two UTF-16 units, so most strings need no counting.
  if (s.length < min || s.length > 2 * max) return false;
  let n = 0;
  for (const _ of s) n++;
  return n >= min && n <= max;
}

/**
 * Whether the edge will accept `name` as a mark and echo it unchanged. A lone surrogate is
 * refused: it has no UTF-8 form, so the echo would come back with a different name.
 */
export function isMarkName(name: unknown): name is string {
  return typeof name === 'string' && isLength(name, 1, MAX_MARK_NAME) && !/\p{Surrogate}/u.test(name);
}

/** One `media` frame. `audio` must hold 1 to {@link MAX_AUDIO_BYTES} bytes. */
export function encodeMedia(audio: Uint8Array): string {
  if (audio.length < 1 || audio.length > MAX_AUDIO_BYTES) {
    throw new RangeError(`audio must be 1 to ${MAX_AUDIO_BYTES} bytes`);
  }
  // Base64 needs no JSON escaping.
  const payload = Buffer.from(audio.buffer, audio.byteOffset, audio.length).toString('base64');
  return `{"event":"media","payload":"${payload}"}`;
}

/** One `mark` frame. */
export function encodeMark(name: string): string {
  if (!isMarkName(name)) throw new RangeError(`a mark name must be 1 to ${MAX_MARK_NAME} characters`);
  return JSON.stringify({ event: 'mark', name });
}

/** One `clear` frame. */
export function encodeClear(): string {
  return '{"event":"clear"}';
}

/** Size in bytes of the text frame that carries `audioBytes` bytes of audio, or a few more. */
export function encodedAudioSize(audioBytes: number): number {
  return Math.ceil(audioBytes / 3) * 4 + 34;
}
