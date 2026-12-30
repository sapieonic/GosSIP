import type { Logger } from '../logger.js';
import { checkNumber } from '../options.js';
import { ClipPlayback, type ClipOptions, type ClipPort, type MarkOutcome } from './clip.js';
import { SafeEmitter } from './emitter.js';
import {
  BYTES_PER_MS,
  EDGE_PLAYOUT_MS,
  FRAME_BYTES,
  MAX_AUDIO_BYTES,
  encodeClear,
  encodeMark,
  encodeMedia,
  encodedAudioSize,
  isMarkName,
  parseEdgeFrame,
  type DtmfFrame,
  type EdgeFrame,
  type MarkFrame,
  type StartFrame,
  type StopFrame,
} from './frames.js';
import { safeLogger } from './log.js';
import {
  SOCKET_CLOSED,
  SOCKET_OPEN,
  messageSize,
  messageText,
  systemClock,
  type MediaSocket,
  type MediaSocketData,
  type MonotonicClock,
} from './socket.js';

export interface MediaSessionOptions {
  readonly logger?: Logger;
  /**
   * Most bytes that may wait in the socket (`bufferedAmount`) before audio is refused with
   * `backpressure`. Default 65536, about 6 s of audio: a socket that far behind is not coming back
   * in time for the audio to be of use.
   */
  readonly maxBufferedBytes?: number;
  /** Longer messages are dropped unread. Default 262144, above the largest possible `start`. */
  readonly maxMessageBytes?: number;
  /** How often the edge is pinged. Default 5000. */
  readonly pingIntervalMs?: number;
  /**
   * A socket silent for this long (no message, ping or pong) is dropped. Default 15000. The edge
   * pings every 5 s, also while the call is on hold, so a healthy socket is never this quiet.
   */
  readonly idleTimeoutMs?: number;
  /** How long `start` may take to arrive. Default 10000. */
  readonly startTimeoutMs?: number;
  /** How long the edge has to finish closing after `stop` or {@link MediaSession.close}. Default 5000. */
  readonly closeTimeoutMs?: number;
  /** For tests. */
  readonly clock?: MonotonicClock;
}

/** What became of something you sent. Sending never throws. */
export type SendResult =
  | 'sent'
  /** `start` has not arrived yet, so the call is not known. */
  | 'not_started'
  /** The socket is closed or closing, or the edge has sent `stop`. */
  | 'closed'
  /** The audio buffer was empty. */
  | 'empty'
  /** Not a valid mark name, or one kept for the SDK. */
  | 'invalid'
  /** More than 2 s of audio at once. Nothing was sent. Use {@link MediaSession.playClip}. */
  | 'too_large'
  /**
   * The edge's queue has no room: with this audio, more than 2 s would be waiting to be played, and the
   * edge would drop the oldest of it. Nothing was sent. Try again as {@link MediaSession.queuedMs} falls.
   */
  | 'queue_full'
  /**
   * Too much waits in this process ({@link MediaSession.bufferedAmount}), or 128 marks have not come
   * back. Nothing was sent. The operating system holds much more before this shows: marks that do not
   * come back in time are the reliable sign of a slow network.
   */
  | 'backpressure';

export interface AudioEvent {
  /** 20 ms (160 bytes) of A-law audio. Yours to keep. */
  readonly audio: Buffer;
  /** Per socket: starts at 1 with `start`, and starts again on a new socket. */
  readonly sequence: number;
  /** Media time in ms since the call's first `start`. */
  readonly timestamp: number;
  /** Audio frames (20 ms each) the edge dropped just before this one because we read too slowly. */
  readonly lostFrames: number;
}

export type MediaErrorCode =
  /** A binary message. The edge sends only text. */
  | 'binary_message'
  | 'message_too_large'
  | 'invalid_frame'
  /** `start` broke the contract. The socket is closed: without it the call is unknown. */
  | 'invalid_start'
  | 'frame_before_start'
  | 'duplicate_start'
  | 'frame_after_stop'
  /** `start` did not arrive in time. The socket is closed. */
  | 'start_timeout'
  /** Nothing was heard from the edge for too long. The socket is dropped. */
  | 'idle_timeout'
  | 'socket_error'
  /** One of your listeners threw, or returned a promise that rejected. */
  | 'listener_error';

/** Something went wrong. For information: the session has already dealt with it. */
export interface MediaErrorEvent {
  readonly code: MediaErrorCode;
  /** Safe to log: never holds message content, URLs, tokens or numbers. */
  readonly detail: string;
  /** What was thrown, for `listener_error` and `socket_error`. */
  readonly cause?: unknown;
}

export interface MediaCloseEvent {
  /** The WebSocket close code. 1006 when the connection ended without a close handshake. */
  readonly code: number;
  /**
   * True if the edge said the call is over (`stop`). False means only this socket is gone: the
   * edge keeps the call up and connects again.
   */
  readonly stopped: boolean;
  /** Marks you sent on this socket that were not echoed on it, oldest first. */
  readonly unechoedMarks: readonly string[];
}

export interface MediaSessionEvents {
  start: StartFrame;
  audio: AudioEvent;
  dtmf: DtmfFrame;
  mark: MarkFrame;
  stop: StopFrame;
  close: MediaCloseEvent;
  error: MediaErrorEvent;
}

export interface MediaSessionStats {
  readonly messagesReceived: number;
  /** Messages dropped because they broke the contract or came at the wrong time. */
  readonly messagesInvalid: number;
  /** Frames with an event this version does not know. */
  readonly messagesUnknown: number;
  /** Audio frames the edge dropped because we read too slowly. */
  readonly audioFramesLost: number;
  readonly audioBytesSent: number;
  /** Audio bytes refused with `queue_full` or `backpressure`. */
  readonly audioBytesRefused: number;
}

/** Marks with this prefix belong to the SDK and are never seen by the application. */
const CLIP_MARK_PREFIX = 'gossip-sdk:clip:';

/**
 * The edge holds at most 128 unplayed marks per call and reports the oldest as cleared beyond
 * that. Staying within the limit here means `cleared` always says what it seems to say.
 */
const MAX_PENDING_MARKS = 128;

const CLEAR_RETRY_MS = 50;

const CLOSE_NORMAL = 1000;
const CLOSE_POLICY = 1008;
/** What WebSocket libraries report when no close frame was received. */
const CLOSE_ABNORMAL = 1006;

type State = 'waiting' | 'live' | 'stopped' | 'closing' | 'closed';

interface PendingMark {
  readonly name: string;
  /** Set for the SDK's own marks: told the outcome in place of a `mark` event. */
  readonly settle?: (outcome: MarkOutcome) => void;
  /** The value of `#sent` when it was sent. */
  readonly upTo: number;
  /** Bytes of audio sent before it, since the last clear. */
  readonly ahead: number;
  /** A clear was sent after it, and its audio. */
  cleared: boolean;
}

/** @internal */
export function checkSessionOptions(where: string, options: MediaSessionOptions): void {
  const names = ['maxBufferedBytes', 'maxMessageBytes', 'pingIntervalMs', 'idleTimeoutMs', 'startTimeoutMs', 'closeTimeoutMs'] as const;
  for (const name of names) if (options[name] !== undefined) checkNumber(where, name, options[name]);
}

/**
 * One media WebSocket: checks and decodes what the edge sends, and encodes what you send.
 *
 * Create it in the same tick in which the socket opens, or its first messages are missed.
 *
 * A session is one socket, not one call. When a socket drops, the edge keeps the call up and
 * opens a new one; `MediaCallRegistry` joins those into one `MediaCall`, and most applications
 * should use that.
 */
export class MediaSession extends SafeEmitter<MediaSessionEvents> {
  readonly #socket: MediaSocket;
  readonly #log: Logger;
  readonly #clock: MonotonicClock;
  readonly #maxBuffered: number;
  readonly #maxMessage: number;
  readonly #idleTimeout: number;
  readonly #closeTimeout: number;

  #state: State = 'waiting';
  /** `stop` arrived. Kept apart from the state, which moves on to closing. */
  #stopped = false;
  #start: StartFrame | undefined;
  #lastSequence = 0;
  #lastActivity: number;
  #lostSinceAudio = 0;
  #pinger: NodeJS.Timeout | undefined;
  #deadline: NodeJS.Timeout | undefined;

  #marks: PendingMark[] = [];
  #unechoed: string[] = [];
  #stale: string[] = [];
  /** Marks reported on an echo that may have been a stale one. Another echo may follow. */
  #answered: string[] = [];

  // An estimate of the edge's play-out queue: when the audio sent so far will have been played.
  #playoutEnds = 0;
  #partialBytes = 0;
  // Not an estimate: the audio sent, in bytes with padding, and how much of it an echo or a clear has
  // shown to be out of that queue.
  #sent = 0;
  #confirmed = 0;
  #sentAtClear = 0;
  #clip: ClipPlayback | undefined;
  #clipCount = 0;
  /** Set while the clear of a cancelled clip waits for room in the socket. */
  #owedClear: NodeJS.Timeout | undefined;

  readonly #loggedCodes = new Set<MediaErrorCode>();
  readonly #stats = {
    messagesReceived: 0,
    messagesInvalid: 0,
    messagesUnknown: 0,
    audioFramesLost: 0,
    audioBytesSent: 0,
    audioBytesRefused: 0,
  };

  constructor(socket: MediaSocket, options: MediaSessionOptions = {}) {
    super();
    checkSessionOptions('MediaSession', options);
    this.#socket = socket;
    this.#log = safeLogger(options.logger);
    this.#clock = options.clock ?? systemClock;
    this.#maxBuffered = options.maxBufferedBytes ?? 64 * 1024;
    this.#maxMessage = options.maxMessageBytes ?? 256 * 1024;
    this.#idleTimeout = options.idleTimeoutMs ?? 15_000;
    this.#closeTimeout = options.closeTimeoutMs ?? 5_000;
    this.#lastActivity = this.#clock.now();

    socket.on('message', this.#onMessage);
    socket.on('close', this.#onClose);
    socket.on('ping', this.#onActivity);
    socket.on('pong', this.#onActivity);
    // Never removed: `ws` can report an error after the close, and an 'error' event without a
    // listener would end the process.
    socket.on('error', this.#onError);

    if (socket.readyState === SOCKET_CLOSED) {
      // It closed before we were created, so its close event is gone. Later, so that the caller
      // can add listeners first.
      queueMicrotask(() => this.#finish(CLOSE_ABNORMAL));
      return;
    }
    this.#pinger = setInterval(() => this.#checkAlive(), options.pingIntervalMs ?? 5_000);
    this.#pinger.unref();
    this.#setDeadline(options.startTimeoutMs ?? 10_000, () => {
      this.#report('start_timeout', 'no start frame');
      this.close(CLOSE_POLICY, 'no start frame');
    });
  }

  /** The `start` frame, once it has arrived. */
  get start(): StartFrame | undefined {
    return this.#start;
  }

  /** The marks sent on this socket that will never be echoed on it. Filled by `stop` and the close. */
  get unechoedMarks(): readonly string[] {
    return this.#unechoed;
  }

  /** Whether audio can be sent now. */
  get isLive(): boolean {
    return this.#state === 'live';
  }

  get stats(): MediaSessionStats {
    return { ...this.#stats };
  }

  /** Bytes that wait in this process for the operating system to take them. */
  get bufferedAmount(): number {
    return this.#socket.bufferedAmount;
  }

  /**
   * About how much of the audio you sent is still waiting to be played, in ms. The edge keeps at
   * most 2000. It is reckoned from the amount sent and the time passed, so it does not see the
   * network: audio that arrives 150 ms late waits 150 ms longer at the edge than this says. So plan
   * for at most 1500. For certainty use marks.
   */
  get queuedMs(): number {
    return Math.max(0, this.#playoutEnds - this.#clock.now());
  }

  /**
   * Sends A-law audio (8000 Hz, mono), 1 to 16000 bytes (2 s). Longer audio is `too_large`: the edge
   * keeps 2 s, so the beginning would never be heard.
   *
   * It is not paced. The edge plays in real time and drops the *oldest* audio beyond those 2 s, so
   * audio that cannot fit any more is refused as `queue_full`. To allow for the network, send only while
   * `queuedMs + audio.length / 8 <= 1500` (docs/media.md has the loop). For audio that is ready in
   * advance use {@link playClip}.
   */
  sendAudio(audio: Uint8Array): SendResult {
    const refused = this.#refusal();
    if (refused) return refused;
    if (audio.length === 0) return 'empty';
    if (audio.length > MAX_AUDIO_BYTES) return 'too_large';
    this.#payClear();
    const ms = audio.length / BYTES_PER_MS;
    const full =
      this.#owedClear || this.#socket.bufferedAmount + encodedAudioSize(audio.length) > this.#maxBuffered
        ? 'backpressure'
        : // Rounded down: adding up fractions must not refuse the last of exactly 2 s.
          Math.floor(this.queuedMs + ms) > EDGE_PLAYOUT_MS && 'queue_full';
    if (full) {
      this.#stats.audioBytesRefused += audio.length;
      return full;
    }
    if (!this.#write(encodeMedia(audio))) return 'closed';
    this.#stats.audioBytesSent += audio.length;
    this.#sent += audio.length;
    this.#partialBytes = (this.#partialBytes + audio.length) % FRAME_BYTES;
    this.#queue(ms);
    return 'sent';
  }

  /**
   * Sends a mark: a checkpoint after the audio sent so far. A `mark` event with the same name
   * follows when that audio has been played (`cleared: false`) or dropped (`cleared: true`).
   *
   * Use each name once per call. 1 to 256 characters.
   */
  sendMark(name: string): SendResult {
    if (!isMarkName(name) || name.startsWith(CLIP_MARK_PREFIX)) return 'invalid';
    return this.#mark(name);
  }

  /**
   * Drops all audio the edge has not played yet (barge-in). Marks still waiting come back with
   * `cleared: true`, and a clip that is playing ends as `cleared`.
   */
  clear(): SendResult {
    const result = this.#sendClear();
    // Now, not when the echo returns: a clip must not send more audio after the clear.
    if (result === 'sent') this.#clip?.end('cleared');
    return result;
  }

  /**
   * Plays a prepared A-law clip of any length, sending it at the pace the edge plays it. One clip
   * at a time per socket: a second one ends at once as `busy`.
   */
  playClip(clip: Uint8Array, options: ClipOptions = {}): ClipPlayback {
    if (this.#clip) return ClipPlayback.over('busy');
    if (this.#refusal()) return ClipPlayback.over('ended');
    // With the stream id: the echo of a clip's mark can be held over to the call's next socket, and
    // must not be taken for the mark of a clip there.
    const prefix = `${CLIP_MARK_PREFIX}${this.#start?.stream_id}:${++this.#clipCount}:`;
    const port: ClipPort = {
      send: (audio) => this.sendAudio(audio),
      mark: (n, settle) => this.#mark(prefix + n, settle),
      clear: () => this.#clearSoon(),
      queuedMs: () => this.queuedMs,
      unconfirmedBytes: () => this.#sent - this.#confirmed,
      finished: () => {
        this.#clip = undefined;
      },
    };
    const playback = new ClipPlayback(port, clip, options);
    this.#clip = playback;
    playback.begin();
    return playback;
  }

  /**
   * Closes the socket. **This does not hang up.** Whatever the code, the edge keeps the call up
   * and connects again. To end the call use `DELETE /v1/calls/{id}`.
   *
   * No more frames are delivered after it; the `close` event still is.
   */
  close(code: number = CLOSE_NORMAL, reason = ''): void {
    if (this.#state === 'closing' || this.#state === 'closed') return;
    this.#state = 'closing';
    this.#settleMarks();
    this.#clearTimers();
    try {
      this.#socket.close(code, reason);
    } catch {
      // A code the library refuses. The socket has to go all the same.
      this.#drop();
      return;
    }
    this.#setDeadline(this.#closeTimeout, () => this.#drop());
  }

  /**
   * @internal For the registry, while it handles a resumed `start`. The marks lost with the call's
   * previous socket: the edge echoes those it had received right after `start`, before any other
   * frame. They have been reported already, so this session drops their echoes.
   *
   * Such an echo has the timestamp of `start` itself: `leaveGap` in internal/media/bridge.go sends
   * both without letting the media clock move. The clock moves with every 20 ms tick, also on hold
   * and when the trunk is silent, so the echo of a mark that had to wait for audio has a later one.
   */
  ignoreEchoes(names: readonly string[]): void {
    this.#stale = [...names];
  }

  /** Why nothing can be sent now, if so. */
  #refusal(): SendResult | undefined {
    if (this.#state === 'waiting') return 'not_started';
    if (this.#state !== 'live' || this.#socket.readyState !== SOCKET_OPEN) return 'closed';
    return undefined;
  }

  /** Marks and clears get twice the room audio has: a clear matters most when much is queued. */
  #controlRefusal(): SendResult | undefined {
    return this.#socket.bufferedAmount > 2 * this.#maxBuffered ? 'backpressure' : undefined;
  }

  #sendClear(): SendResult {
    const refused = this.#refusal() ?? this.#controlRefusal();
    if (refused) return refused;
    if (!this.#write(encodeClear())) return 'closed';
    clearTimeout(this.#owedClear);
    this.#owedClear = undefined;
    this.#playoutEnds = 0;
    this.#partialBytes = 0;
    this.#confirmed = this.#sent;
    this.#sentAtClear = this.#sent;
    for (const mark of this.#marks) mark.cleared ||= mark.ahead > 0;
    return 'sent';
  }

  /**
   * For a clip that is over already, so there is nobody to try again. Nothing else is sent before
   * this clear: it would drop that too.
   */
  #clearSoon(): void {
    clearTimeout(this.#owedClear);
    this.#owedClear = undefined;
    if (this.#sendClear() !== 'backpressure') return;
    this.#owedClear = setTimeout(() => this.#clearSoon(), CLEAR_RETRY_MS);
    this.#owedClear.unref();
  }

  #payClear(): void {
    if (this.#owedClear) this.#clearSoon();
  }

  #mark(name: string, settle?: PendingMark['settle']): SendResult {
    this.#payClear();
    const refused = this.#refusal() ?? this.#controlRefusal();
    if (refused) return refused;
    if (this.#owedClear) return 'backpressure';
    if (this.#marks.length >= MAX_PENDING_MARKS) return 'backpressure';
    if (!this.#write(encodeMark(name))) return 'closed';
    // The edge fills an unfinished 20 ms frame with silence before a mark.
    const padding = this.#partialBytes > 0 ? FRAME_BYTES - this.#partialBytes : 0;
    this.#partialBytes = 0;
    this.#sent += padding;
    const ahead = this.#sent - this.#sentAtClear;
    this.#marks.push({ name, upTo: this.#sent, ahead, cleared: false, ...(settle && { settle }) });
    this.#queue(padding / BYTES_PER_MS);
    return 'sent';
  }

  #write(text: string): boolean {
    try {
      this.#socket.send(text);
      return true;
    } catch (err) {
      this.#report('socket_error', 'send failed', err);
      return false;
    }
  }

  #queue(ms: number): void {
    this.#playoutEnds = Math.max(this.#clock.now(), this.#playoutEnds) + ms;
  }

  // -------------------------------------------------------------------------------------------
  // From the socket. None of these may throw: the exception would surface in the WebSocket
  // library, or end the process.

  readonly #onActivity = (): void => {
    this.#lastActivity = this.#clock.now();
  };

  readonly #onMessage = (data: MediaSocketData, isBinary?: boolean): void => {
    this.#onActivity();
    if (this.#state === 'closing' || this.#state === 'closed') return;
    this.#stats.messagesReceived++;
    // `ws` always says which it is; a library that does not gives text as a string.
    if (isBinary ?? typeof data !== 'string') return this.#reject('binary_message', 'binary message');
    if (messageSize(data) > this.#maxMessage) return this.#reject('message_too_large', 'message too large');

    const parsed = parseEdgeFrame(messageText(data));
    if (parsed.kind === 'unknown') {
      this.#stats.messagesUnknown++;
      this.#advance(parsed.sequence);
      return;
    }
    if (parsed.kind === 'invalid') {
      if (this.#state === 'waiting' && parsed.event === 'start') {
        this.#reject('invalid_start', parsed.detail);
        this.close(CLOSE_POLICY, 'invalid start frame');
        return;
      }
      this.#advance(parsed.sequence);
      return this.#reject('invalid_frame', parsed.event ? `${parsed.event}: ${parsed.detail}` : parsed.detail);
    }
    this.#onFrame(parsed.frame);
  };

  #onFrame(frame: EdgeFrame): void {
    if (this.#state === 'stopped') return this.#reject('frame_after_stop', frame.event);
    if (frame.event === 'start') {
      if (this.#start) return this.#reject('duplicate_start', 'start');
      return this.#onStart(frame);
    }
    if (this.#state === 'waiting') return this.#reject('frame_before_start', frame.event);

    this.#advance(frame.sequence);
    // The echoes held over from the previous socket come before everything else.
    if (frame.event !== 'mark') this.#stale = [];

    switch (frame.event) {
      case 'media': {
        const { audio, sequence, timestamp } = frame;
        const lostFrames = this.#lostSinceAudio;
        this.#lostSinceAudio = 0;
        return this.emit('audio', { audio, sequence, timestamp, lostFrames });
      }
      case 'dtmf':
        return this.emit('dtmf', frame);
      case 'mark':
        return this.#onMark(frame);
      case 'stop':
        this.#state = 'stopped';
        this.#stopped = true;
        this.#clearTimers();
        this.#settleMarks();
        // The edge closes the socket next. Do not wait for it for ever.
        this.#setDeadline(this.#closeTimeout, () => this.#drop());
        return this.emit('stop', frame);
    }
  }

  /**
   * Counts lost audio from the sequence number. Every frame on the socket has one, so this is for
   * every frame, also those we cannot read. Only audio is ever dropped by the edge, but the gap can
   * show up on any frame that follows it.
   */
  #advance(sequence: number | undefined): void {
    if (sequence === undefined || this.#state !== 'live') return;
    const lost = Math.max(0, sequence - this.#lastSequence - 1);
    this.#lastSequence = Math.max(this.#lastSequence, sequence);
    this.#lostSinceAudio += lost;
    this.#stats.audioFramesLost += lost;
  }

  #onStart(frame: StartFrame): void {
    this.#start = frame;
    this.#state = 'live';
    this.#lastSequence = frame.sequence;
    this.#clearDeadline();
    this.emit('start', frame);
  }

  #onMark(frame: MarkFrame): void {
    let cleared = frame.cleared;
    const index = this.#marks.findIndex((m) => m.name === frame.name);
    const stale = frame.timestamp === this.#start?.timestamp ? this.#stale.indexOf(frame.name) : -1;
    if (stale >= 0) {
      this.#stale.splice(stale, 1);
      const again = this.#marks[index];
      // The same name was sent again. If that one had to wait for audio, this is not its echo.
      if (!again || (again.ahead > FRAME_BYTES && !again.cleared)) return;
      // It had not, so this can be either echo. But then we know what became of it: say so now, and
      // drop the other echo if there is one.
      this.#answered.push(frame.name);
      cleared = again.cleared;
    } else if (index < 0) {
      const answered = this.#answered.indexOf(frame.name);
      if (answered >= 0) {
        this.#answered.splice(answered, 1);
        return;
      }
    }
    const [mark] = index >= 0 ? this.#marks.splice(index, 1) : [];
    if (mark) this.#confirmed = Math.max(this.#confirmed, mark.upTo);
    if (mark?.settle) return mark.settle(frame.cleared ? 'cleared' : 'played');
    // A clip's mark from an earlier socket, perhaps of a process that is gone.
    if (frame.name.startsWith(CLIP_MARK_PREFIX)) return;
    this.emit('mark', { ...frame, cleared });
  }

  readonly #onError = (err: unknown): void => {
    // The library closes the socket itself after an error, and reports that separately.
    if (this.#state !== 'closed') this.#report('socket_error', 'socket error', err);
  };

  readonly #onClose = (code?: number): void => {
    this.#finish(typeof code === 'number' ? code : CLOSE_ABNORMAL);
  };

  // -------------------------------------------------------------------------------------------

  #checkAlive(): void {
    if (this.#clock.now() - this.#lastActivity >= this.#idleTimeout) {
      this.#report('idle_timeout', 'nothing heard from the edge');
      this.#drop();
      return;
    }
    if (this.#socket.readyState !== SOCKET_OPEN) return;
    try {
      this.#socket.ping();
    } catch (err) {
      this.#report('socket_error', 'ping failed', err);
    }
  }

  /** Ends the connection without waiting for the other side. */
  #drop(): void {
    try {
      if (this.#socket.terminate) this.#socket.terminate();
      else this.#socket.close();
    } catch {
      // Nothing more can be done with it.
    }
    this.#finish(CLOSE_ABNORMAL);
  }

  #finish(code: number): void {
    if (this.#state === 'closed') return;
    this.#state = 'closed';
    this.#clearTimers();
    this.#socket.off?.('message', this.#onMessage);
    this.#socket.off?.('close', this.#onClose);
    this.#socket.off?.('ping', this.#onActivity);
    this.#socket.off?.('pong', this.#onActivity);
    this.#settleMarks();
    this.emit('close', { code, stopped: this.#stopped, unechoedMarks: this.#unechoed });
  }

  /** No echo will come any more: end the clip, and keep the application's marks for `close`. */
  #settleMarks(): void {
    const marks = this.#marks;
    this.#marks = [];
    this.#clip?.end('ended');
    for (const mark of marks) {
      if (!mark.settle) this.#unechoed.push(mark.name);
    }
  }

  #setDeadline(ms: number, then: () => void): void {
    this.#clearDeadline();
    this.#deadline = setTimeout(then, ms);
    this.#deadline.unref();
  }

  #clearDeadline(): void {
    clearTimeout(this.#deadline);
    this.#deadline = undefined;
  }

  #clearTimers(): void {
    this.#clearDeadline();
    clearInterval(this.#pinger);
    this.#pinger = undefined;
    clearTimeout(this.#owedClear);
    this.#owedClear = undefined;
  }

  #reject(code: MediaErrorCode, detail: string): void {
    this.#stats.messagesInvalid++;
    this.#report(code, detail);
  }

  #report(code: MediaErrorCode, detail: string, cause?: unknown): void {
    // Once per kind: a fault that repeats with every frame must not fill the log.
    if (!this.#loggedCodes.has(code)) {
      this.#loggedCodes.add(code);
      this.#log.warn({ ...this.#ids(), code, detail }, 'media socket problem');
    }
    this.emit('error', cause === undefined ? { code, detail } : { code, detail, cause });
  }

  protected override onListenerError(event: string, err: unknown): void {
    if (event === 'error') {
      // Reporting this one as another error event could go on for ever.
      if (this.isFirstFailure(event)) this.#log.error({ ...this.#ids(), event }, 'media listener failed');
      return;
    }
    this.#report('listener_error', `listener for ${event} failed`, err);
  }

  #ids(): Record<string, unknown> {
    return { call_id: this.#start?.call_id, stream_id: this.#start?.stream_id };
  }
}
