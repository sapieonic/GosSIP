import type { Logger } from '../logger.js';
import { ClipPlayback, type ClipOptions } from './clip.js';
import { SafeEmitter } from './emitter.js';
import type { DtmfFrame, StartFrame } from './frames.js';
import { safeLogger } from './log.js';
import {
  MediaSession,
  type AudioEvent,
  type MediaErrorEvent,
  type MediaSessionOptions,
  type SendResult,
} from './session.js';
import { systemClock, type MediaSocket, type MonotonicClock } from './socket.js';

/** Extra time after the edge must have given up, for the last socket to reach us. */
const GRACE_MARGIN_MS = 2_000;
/**
 * How long the edge may take to notice a connection that died without a close handshake: it pings
 * every 5 s and gives each ping 10 s. Its reconnect window starts only then.
 */
const EDGE_DETECTION_MS = 15_000;
const CLOSE_ABNORMAL = 1006;
const CLOSE_NORMAL = 1000;
const CLOSE_GOING_AWAY = 1001;

export type CallEndCause =
  /** The edge sent `stop`. */
  | 'stop'
  /** You reported the call's `hangup` or `inbound-status` callback. */
  | 'hangup'
  /** The socket dropped and the edge did not come back in time. */
  | 'grace_expired'
  /** {@link MediaCallRegistry.close} was called. The call itself may live on, on another replica. */
  | 'shutdown';

export interface MediaCallEnded {
  readonly callId: string;
  readonly cause: CallEndCause;
  /** The reason from `stop`, or the one given to {@link MediaCallRegistry.hangup}. */
  readonly reason: string | null;
  /** The call, if a socket for it was ever seen here. */
  readonly call: MediaCall | null;
}

/** The socket dropped. The edge keeps the call up and is connecting again. */
export interface MediaInterrupted {
  readonly closeCode: number;
  /** How long this call waits for a new socket before it ends as `grace_expired`. */
  readonly graceMs: number;
}

/** A new socket has taken over. */
export interface MediaResumed {
  readonly start: StartFrame;
  readonly previousStreamId: string;
}

export interface CallMarkEvent {
  readonly name: string;
  readonly cleared: boolean;
  /**
   * `edge`: the edge echoed it. `sdk`: no echo can come any more because the socket dropped or the
   * call ended; reported as cleared, although its audio may have been heard.
   */
  readonly source: 'edge' | 'sdk';
}

export interface MediaCallEvents {
  audio: AudioEvent;
  dtmf: DtmfFrame;
  mark: CallMarkEvent;
  interrupted: MediaInterrupted;
  resumed: MediaResumed;
  ended: MediaCallEnded;
  error: MediaErrorEvent;
}

export interface OrphanStream {
  readonly callId: string;
  readonly start: StartFrame;
  /** Why this call had already ended here. */
  readonly endedBy: CallEndCause;
}

export interface MediaCallRegistryEvents {
  /**
   * A call this registry did not know has its first socket. Add your listeners before you return.
   *
   * If `call.start.resumed` is true, the call is older than this process, or was on another
   * replica: take it over, or end it with `DELETE /v1/calls/{id}`.
   */
  call: MediaCall;
  /** A call has ended. Exactly once for each call id. */
  ended: MediaCallEnded;
  /**
   * The edge opened a socket for a call that has already ended here. The socket is closed. The
   * call may still be up at the edge, so end it with `DELETE /v1/calls/{id}` (404 is fine).
   */
  orphan: OrphanStream;
  error: MediaErrorEvent;
}

export interface MediaCallRegistryOptions extends MediaSessionOptions {
  /**
   * The operator's `GOSSIP_STREAM_RECONNECT_WINDOW`, in ms. Default 10000, which is the edge's
   * default. If it is set too low, calls end here that the edge brings back a moment later.
   */
  readonly reconnectWindowMs?: number;
  /**
   * How long an ended call is remembered, so that late sockets and repeated callbacks do not end it
   * again. Default 900000 (15 min). The edge repeats a callback for up to 10 min, so do not go below that.
   */
  readonly rememberEndedMs?: number;
  /** The most ended calls to remember, at least 1. Default 30000: 33 ended calls a second for 15 min. */
  readonly maxRemembered?: number;
}

/** @internal What a call needs from the registry it belongs to. */
interface CallOwner {
  readonly reconnectWindowMs: number;
  expired(call: MediaCall): void;
  stopped(call: MediaCall, reason: string): void;
}

/**
 * The live audio of one call, across every socket the edge opens for it.
 *
 * While the socket is down (between `interrupted` and `resumed`) the caller hears silence, and
 * what they say and dial is lost. Audio you sent that was not played yet is **dropped by the edge
 * when the socket drops, never played later**: on `resumed`, send again what still matters.
 */
export class MediaCall extends SafeEmitter<MediaCallEvents> {
  readonly callId: string;
  readonly #owner: CallOwner;
  readonly #log: Logger;
  #start: StartFrame;
  #session: MediaSession | undefined;
  #unsubscribe: Array<() => void> = [];
  readonly #streams = new Set<string>();
  #lostMarks: string[] = [];
  #grace: NodeJS.Timeout | undefined;
  #ended: MediaCallEnded | undefined;

  /** @internal Calls are made by {@link MediaCallRegistry}. */
  constructor(owner: CallOwner, session: MediaSession, start: StartFrame, log: Logger) {
    super();
    this.callId = start.call_id;
    this.#owner = owner;
    this.#log = log;
    this.#start = start;
    this.#attach(session, start);
  }

  /** The latest `start` frame. The call's own fields are the same in all of them. */
  get start(): StartFrame {
    return this.#start;
  }

  /** Whether there is a socket now. */
  get isConnected(): boolean {
    return this.#session?.isLive ?? false;
  }

  get isEnded(): boolean {
    return this.#ended !== undefined;
  }

  /** See {@link MediaSession.queuedMs}. */
  get queuedMs(): number {
    return this.#session?.queuedMs ?? 0;
  }

  /** See {@link MediaSession.sendAudio}. `closed` while there is no socket: the audio is not kept. */
  sendAudio(audio: Uint8Array): SendResult {
    return this.#session?.sendAudio(audio) ?? 'closed';
  }

  /** See {@link MediaSession.sendMark}. Each mark that was `sent` gives exactly one `mark` event. */
  sendMark(name: string): SendResult {
    return this.#session?.sendMark(name) ?? 'closed';
  }

  /** See {@link MediaSession.clear}. */
  clear(): SendResult {
    return this.#session?.clear() ?? 'closed';
  }

  /** See {@link MediaSession.playClip}. A clip does not go on by itself on a new socket. */
  playClip(clip: Uint8Array, options?: ClipOptions): ClipPlayback {
    return this.#session?.playClip(clip, options) ?? ClipPlayback.over('ended');
  }

  /**
   * @internal Whether `start` belongs to an older socket than the one we have. Upgrades that were
   * verified at different speeds can arrive in the wrong order.
   */
  isOutdated(start: StartFrame): boolean {
    const latest = this.#start;
    if (this.#streams.has(start.stream_id)) return true;
    if (start.previous_stream_id === latest.stream_id) return false;
    if (latest.previous_stream_id === start.stream_id) return true;
    if (!start.resumed && latest.resumed) return true;
    return start.timestamp < latest.timestamp;
  }

  /** @internal Moves the call to a new socket. */
  takeOver(session: MediaSession, start: StartFrame): void {
    // Always `interrupted` before `resumed`, also when the new socket is here before we notice
    // that the old one is dead.
    this.#interrupt(CLOSE_ABNORMAL);
    if (this.#ended) {
      // By a listener, just now.
      session.close(CLOSE_NORMAL, 'call has ended');
      return;
    }
    clearTimeout(this.#grace);
    this.#start = start;
    session.ignoreEchoes(this.#lostMarks);
    this.#lostMarks = [];
    this.#attach(session, start);
    this.#log.info({ call_id: this.callId, stream_id: start.stream_id }, 'media resumed');
    this.emit('resumed', { start, previousStreamId: start.previous_stream_id ?? '' });
  }

  /** @internal The registry has decided that the call is over. */
  finish(ended: MediaCallEnded): void {
    if (this.#ended) return;
    this.#ended = ended;
    clearTimeout(this.#grace);
    this.#reportLost(this.#release(ended.cause === 'shutdown' ? CLOSE_GOING_AWAY : CLOSE_NORMAL));
    this.emit('ended', ended);
  }

  #attach(session: MediaSession, start: StartFrame): void {
    this.#session = session;
    this.#streams.add(start.stream_id);
    this.#unsubscribe = [
      session.on('audio', (e) => this.emit('audio', e)),
      session.on('dtmf', (e) => this.emit('dtmf', e)),
      session.on('mark', ({ name, cleared }) => this.emit('mark', { name, cleared, source: 'edge' })),
      session.on('error', (e) => this.emit('error', e)),
      session.on('stop', (e) => this.#owner.stopped(this, e.reason)),
      session.on('close', (e) => this.#interrupt(e.code)),
    ];
  }

  /** Lets go of the socket. Returns the marks that will never be echoed on it. */
  #release(closeCode: number): readonly string[] {
    const session = this.#session;
    this.#session = undefined;
    for (const remove of this.#unsubscribe) remove();
    this.#unsubscribe = [];
    session?.close(closeCode);
    return session?.unechoedMarks ?? [];
  }

  #interrupt(closeCode: number): void {
    if (!this.#session || this.#ended) return;
    const marks = this.#release(CLOSE_NORMAL);
    this.#lostMarks = [...marks];
    // With a close handshake the edge knows as well as we do, and its window is running already.
    const unnoticed = closeCode === CLOSE_ABNORMAL ? EDGE_DETECTION_MS : 0;
    const graceMs = this.#owner.reconnectWindowMs + unnoticed + GRACE_MARGIN_MS;
    this.#grace = setTimeout(() => this.#owner.expired(this), graceMs);
    this.#grace.unref();
    this.#log.info({ call_id: this.callId, close_code: closeCode, grace_ms: graceMs }, 'media interrupted');
    this.#reportLost(marks);
    if (!this.#ended) this.emit('interrupted', { closeCode, graceMs });
  }

  #reportLost(marks: readonly string[]): void {
    for (const name of marks) this.emit('mark', { name, cleared: true, source: 'sdk' });
  }

  protected override onListenerError(event: string, err: unknown): void {
    if (this.isFirstFailure(event)) this.#log.error({ call_id: this.callId, event }, 'media call listener failed');
    if (event !== 'error') {
      this.emit('error', { code: 'listener_error', detail: `listener for ${event} failed`, cause: err });
    }
  }
}

/**
 * Keeps the media sockets of calls in order, by call id.
 *
 * Give it every media socket ({@link accept}), and the `call_id` of every `hangup` and
 * `inbound-status` callback ({@link hangup}). It gives you one {@link MediaCall} per call that lives
 * through reconnects, and one `ended` event per call id, from whichever sign of the end comes
 * first: the edge's `stop`, the callback, or no new socket within the edge's reconnect window.
 */
export class MediaCallRegistry extends SafeEmitter<MediaCallRegistryEvents> {
  readonly #options: MediaCallRegistryOptions;
  readonly #log: Logger;
  readonly #clock: MonotonicClock;
  readonly #rememberMs: number;
  readonly #maxRemembered: number;
  readonly #owner: CallOwner;
  readonly #calls = new Map<string, MediaCall>();
  /** Sockets whose `start` has not arrived yet. */
  readonly #pending = new Set<MediaSession>();
  /** Calls that have ended, oldest first. Swept when it is added to, so it needs no timer. */
  readonly #remembered = new Map<string, { cause: CallEndCause; at: number }>();
  #closed = false;

  constructor(options: MediaCallRegistryOptions = {}) {
    super();
    this.#options = options;
    this.#log = safeLogger(options.logger);
    this.#clock = options.clock ?? systemClock;
    this.#rememberMs = positive('rememberEndedMs', options.rememberEndedMs ?? 900_000);
    this.#maxRemembered = positive('maxRemembered', options.maxRemembered ?? 30_000);
    this.#owner = {
      reconnectWindowMs: options.reconnectWindowMs ?? 10_000,
      expired: (call) => this.#end(call.callId, 'grace_expired', null),
      stopped: (call, reason) => this.#end(call.callId, 'stop', reason),
    };
  }

  /** The number of calls that have not ended, with or without a socket now. */
  get size(): number {
    return this.#calls.size;
  }

  get(callId: string): MediaCall | undefined {
    return this.#calls.get(callId);
  }

  /**
   * Takes a socket whose upgrade you have verified. Call it in the same tick in which the socket
   * opens. The call it belongs to is read from the `start` frame: the `X-Gossip-Call-Id` header of
   * the upgrade is not signed.
   */
  accept(socket: MediaSocket): MediaSession {
    const session = new MediaSession(socket, this.#options);
    if (this.#closed) {
      session.close(CLOSE_GOING_AWAY);
      return session;
    }
    this.#pending.add(session);
    const removeError = session.on('error', (e) => this.emit('error', e));
    session.once('close', () => this.#pending.delete(session));
    session.once('start', (start) => {
      this.#pending.delete(session);
      removeError(); // From here on the call reports them.
      this.#onStart(session, start);
    });
    return session;
  }

  /**
   * Reports that a call is over, from its `hangup` or `inbound-status` callback. It may come
   * before, during or after the call's socket, and more than once. Returns whether this is what
   * ended the call here.
   */
  hangup(callId: string, reason: string | null = null): boolean {
    return this.#end(callId, 'hangup', reason);
  }

  /**
   * For process shutdown: closes every socket with 1001 and ends every call here as `shutdown`.
   * The calls are not hung up. The edge connects them again, to a replica that is still running.
   */
  close(): void {
    if (this.#closed) return;
    this.#closed = true;
    for (const session of [...this.#pending]) session.close(CLOSE_GOING_AWAY);
    for (const callId of [...this.#calls.keys()]) this.#end(callId, 'shutdown', null);
  }

  #onStart(session: MediaSession, start: StartFrame): void {
    const callId = start.call_id;
    const endedBy = this.#endedBy(callId);
    if (endedBy) {
      this.#log.warn({ call_id: callId, ended_by: endedBy }, 'media socket for a call that has ended');
      session.close(CLOSE_NORMAL, 'call has ended');
      this.emit('orphan', { callId, start, endedBy });
      return;
    }
    const known = this.#calls.get(callId);
    if (known) {
      if (known.isOutdated(start)) {
        this.#log.info({ call_id: callId, stream_id: start.stream_id }, 'outdated media socket closed');
        session.close(CLOSE_NORMAL, 'replaced');
      } else {
        known.takeOver(session, start);
      }
      return;
    }
    const call = new MediaCall(this.#owner, session, start, this.#log);
    this.#calls.set(callId, call);
    this.emit('call', call);
  }

  #end(callId: string, cause: CallEndCause, reason: string | null): boolean {
    if (this.#endedBy(callId)) return false;
    // Remembered first, so that nothing a listener does can end the call twice.
    this.#remember(callId, cause);
    const call = this.#calls.get(callId) ?? null;
    this.#calls.delete(callId);
    const ended: MediaCallEnded = { callId, cause, reason, call };
    this.#log.info({ call_id: callId, cause, reason }, 'media call ended');
    call?.finish(ended);
    this.emit('ended', ended);
    return true;
  }

  #endedBy(callId: string): CallEndCause | undefined {
    const entry = this.#remembered.get(callId);
    return entry && this.#clock.now() - entry.at < this.#rememberMs ? entry.cause : undefined;
  }

  #remember(callId: string, cause: CallEndCause): void {
    const now = this.#clock.now();
    this.#remembered.delete(callId);
    this.#remembered.set(callId, { cause, at: now });
    for (const [id, { at }] of this.#remembered) {
      if (this.#remembered.size <= this.#maxRemembered && now - at < this.#rememberMs) break;
      this.#remembered.delete(id);
    }
  }

  protected override onListenerError(event: string, err: unknown): void {
    if (this.isFirstFailure(event)) this.#log.error({ event }, 'media registry listener failed');
    if (event !== 'error') {
      this.emit('error', { code: 'listener_error', detail: `listener for ${event} failed`, cause: err });
    }
  }
}

/** At start-up, so that a wrong setting is not found out by calls that end twice. */
function positive(name: string, value: number): number {
  if (!(value >= 1)) throw new RangeError(`MediaCallRegistry: ${name} must be at least 1`);
  return value;
}
