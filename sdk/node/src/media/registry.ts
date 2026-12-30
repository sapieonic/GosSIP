import type { Logger } from '../logger.js';
import { checkNumber } from '../options.js';
import { ClipPlayback, type ClipOptions } from './clip.js';
import { SafeEmitter } from './emitter.js';
import type { DtmfFrame, StartFrame } from './frames.js';
import { safeLogger } from './log.js';
import {
  checkSessionOptions,
  MediaSession,
  type AudioEvent,
  type MediaErrorEvent,
  type MediaSessionOptions,
  type MediaSessionStats,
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
  /**
   * The socket dropped and the edge did not come back **to this process** in time. That is not proof
   * that the call has ended: it may be on another replica, and it can come back here as a new
   * `call`. Never bill, release or hang up a call for this alone. Wait for its `hangup` callback, or
   * ask `GET /v1/calls/{id}`.
   */
  | 'lost'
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
  /** How long this call waits for a new socket before it ends here as `lost`. */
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
  /** The proof that it has ended. */
  readonly endedBy: 'stop' | 'hangup';
}

export interface MediaCallRegistryEvents {
  /**
   * A call this registry did not know has its first socket. Add your listeners before you return.
   *
   * If `call.start.resumed` is true, the call is older than this process, or was on another
   * replica: take it over, or end it with `DELETE /v1/calls/{id}`.
   */
  call: MediaCall;
  /**
   * A call has ended here: once per call id in this process, unless a `lost` call comes back. Look at
   * the `cause` before you act on it. After `lost` and `shutdown` the call may well be up.
   */
  ended: MediaCallEnded;
  /**
   * The edge opened a socket for a call that it had said was over: `stop` or the callback came
   * first. The socket is closed. Normally it was only late and there is nothing to do. If it keeps
   * happening, ask `GET /v1/calls/{id}` before you hang anything up.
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

interface Remembered {
  readonly cause: CallEndCause;
  readonly at: number;
  /** For a `lost` call, which may come back. */
  readonly history?: SocketHistory | undefined;
}

/** @internal What a call needs from the registry it belongs to. */
interface CallOwner {
  readonly reconnectWindowMs: number;
  expired(call: MediaCall): void;
  stopped(call: MediaCall, reason: string): void;
}

/** What a call that may come back has to remember of its sockets. */
class SocketHistory {
  /** The latest `start` frame. */
  latest: StartFrame;
  /** Reported as lost, but the edge may still echo them on the next socket. */
  lostMarks: readonly string[] = [];
  readonly #streams = new Set<string>();

  constructor(start: StartFrame) {
    this.latest = start;
  }

  add(start: StartFrame): void {
    this.latest = start;
    this.#streams.add(start.stream_id);
  }

  /**
   * Whether `start` belongs to an older socket than the latest. Upgrades that were verified at
   * different speeds can arrive in the wrong order.
   */
  isOutdated(start: StartFrame): boolean {
    const { latest } = this;
    if (this.#streams.has(start.stream_id)) return true;
    if (start.previous_stream_id === latest.stream_id) return false;
    if (latest.previous_stream_id === start.stream_id) return true;
    if (!start.resumed && latest.resumed) return true;
    return start.timestamp < latest.timestamp;
  }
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
  /** @internal */
  readonly history: SocketHistory;
  #start: StartFrame;
  #session: MediaSession | undefined;
  /** Of the sockets before this one. */
  #pastStats: MediaSessionStats | undefined;
  #unsubscribe: Array<() => void> = [];
  #grace: NodeJS.Timeout | undefined;
  #ended: MediaCallEnded | undefined;

  /** @internal Calls are made by {@link MediaCallRegistry}. */
  constructor(owner: CallOwner, session: MediaSession, start: StartFrame, log: Logger, history?: SocketHistory) {
    super();
    this.callId = start.call_id;
    this.#owner = owner;
    this.#log = log;
    this.#start = start;
    this.history = history ?? new SocketHistory(start);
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

  /** See {@link MediaSession.bufferedAmount}. 0 while there is no socket. */
  get bufferedAmount(): number {
    return this.#session?.bufferedAmount ?? 0;
  }

  /** The totals of all sockets of this call, up to now. A `lost` call that comes back starts at 0. */
  get stats(): MediaSessionStats {
    const past = this.#pastStats;
    const now = this.#session?.stats;
    if (!past || !now) return (past ?? now)!; // A call begins with a socket.
    const total = { ...now };
    for (const key of Object.keys(total) as Array<keyof typeof total>) total[key] += past[key];
    return total;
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
    this.#start = start;
    this.history.add(start);
    session.ignoreEchoes(this.history.lostMarks);
    this.history.lostMarks = [];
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
    this.#pastStats = this.stats;
    this.#session = undefined;
    for (const remove of this.#unsubscribe) remove();
    this.#unsubscribe = [];
    session?.close(closeCode);
    return session?.unechoedMarks ?? [];
  }

  #interrupt(closeCode: number): void {
    if (!this.#session || this.#ended) return;
    const marks = this.#release(CLOSE_NORMAL);
    this.history.lostMarks = marks;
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
 * through reconnects, and its `ended` event, from whichever comes first: the edge's `stop`, the
 * callback, or no new socket here within the edge's reconnect window (`lost`).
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
  readonly #remembered = new Map<string, Remembered>();
  #closed = false;

  constructor(options: MediaCallRegistryOptions = {}) {
    super();
    this.#options = options;
    this.#log = safeLogger(options.logger);
    this.#clock = options.clock ?? systemClock;
    // Now, and not when the first call comes.
    checkSessionOptions('MediaCallRegistry', options);
    const check = (name: string, value: number) => checkNumber('MediaCallRegistry', name, value);
    this.#rememberMs = check('rememberEndedMs', options.rememberEndedMs ?? 900_000);
    this.#maxRemembered = check('maxRemembered', options.maxRemembered ?? 30_000);
    this.#owner = {
      reconnectWindowMs: check('reconnectWindowMs', options.reconnectWindowMs ?? 10_000),
      expired: (call) => this.#end(call.callId, 'lost', null),
      stopped: (call, reason) => this.#end(call.callId, 'stop', reason),
    };
  }

  /** The number of calls that have not ended, with or without a socket now. */
  get size(): number {
    return this.#calls.size;
  }

  /**
   * Whether {@link close} was called. Check it right before you complete an upgrade, and answer 503 if
   * it is true. The edge tries a refused upgrade again for its whole reconnect window, and so finds a
   * replica that is running. A socket that is accepted and then closed uses up one of the call's
   * 5 reconnects instead, and all 5 can be gone within milliseconds.
   */
  get isClosed(): boolean {
    return this.#closed;
  }

  /**
   * Whether the edge has said that this call is over: `stop`, or a callback given to {@link hangup}.
   * False for a call that is only `lost`, or not known here. For refusing an upgrade early, when your
   * `stream_url` holds the call id.
   */
  hasEnded(callId: string): boolean {
    const cause = this.#recall(callId)?.cause;
    return cause === 'stop' || cause === 'hangup';
  }

  get(callId: string): MediaCall | undefined {
    return this.#calls.get(callId);
  }

  /**
   * Takes a socket whose upgrade you have verified. Call it in the same tick in which the socket
   * opens. The call it belongs to is read from the `start` frame: the `X-Gossip-Call-Id` header of
   * the upgrade is not signed.
   *
   * Check {@link isClosed} before the upgrade: after {@link close} the socket is only closed again.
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
   * before, during or after the call's socket, and more than once. A socket that is still open is
   * closed at once. Returns whether this is what
   * ended the call here; false for a call that had ended here already, `lost` ones included.
   */
  hangup(callId: string, reason: string | null = null): boolean {
    // No second `ended`, but from now on it is certain, and the call cannot come back.
    if (this.#recall(callId)?.cause === 'lost') this.#remember(callId, 'hangup');
    return this.#end(callId, 'hangup', reason);
  }

  /**
   * For process shutdown: closes every socket with 1001 and ends every call here as `shutdown`.
   * The calls are not hung up. The edge connects them again, to a replica that is still running,
   * if this one refuses the upgrade (see {@link isClosed}).
   */
  close(): void {
    if (this.#closed) return;
    this.#closed = true;
    for (const session of [...this.#pending]) session.close(CLOSE_GOING_AWAY);
    for (const callId of [...this.#calls.keys()]) this.#end(callId, 'shutdown', null);
  }

  #onStart(session: MediaSession, start: StartFrame): void {
    const callId = start.call_id;
    const past = this.#recall(callId);
    if (past?.cause === 'stop' || past?.cause === 'hangup') {
      this.#log.warn({ call_id: callId, ended_by: past.cause }, 'media socket for a call that has ended');
      session.close(CLOSE_NORMAL, 'call has ended');
      this.emit('orphan', { callId, start, endedBy: past.cause });
      return;
    }
    const known = this.#calls.get(callId);
    if (known) {
      if (known.history.isOutdated(start)) this.#refuseOutdated(session, start);
      else known.takeOver(session, start);
      return;
    }
    // Lost here, and now it is back: from another replica, or because the edge took longer than we
    // waited. A start that is not resumed can only be the call's first one, arriving very late.
    const history = past?.history;
    if (history && (!start.resumed || history.isOutdated(start))) return this.#refuseOutdated(session, start);
    this.#remembered.delete(callId);
    const call = new MediaCall(this.#owner, session, start, this.#log, history);
    this.#calls.set(callId, call);
    this.emit('call', call);
  }

  #refuseOutdated(session: MediaSession, { call_id, stream_id }: StartFrame): void {
    this.#log.info({ call_id, stream_id }, 'outdated media socket closed');
    session.close(CLOSE_NORMAL, 'replaced');
  }

  #end(callId: string, cause: CallEndCause, reason: string | null): boolean {
    if (this.#recall(callId)) return false;
    const call = this.#calls.get(callId) ?? null;
    // Remembered first, so that nothing a listener does can end the call twice.
    this.#remember(callId, cause, cause === 'lost' ? call?.history : undefined);
    this.#calls.delete(callId);
    const ended: MediaCallEnded = { callId, cause, reason, call };
    this.#log.info({ call_id: callId, cause, reason }, 'media call ended');
    call?.finish(ended);
    this.emit('ended', ended);
    return true;
  }

  #recall(callId: string): Remembered | undefined {
    const entry = this.#remembered.get(callId);
    return entry && this.#clock.now() - entry.at < this.#rememberMs ? entry : undefined;
  }

  #remember(callId: string, cause: CallEndCause, history?: SocketHistory): void {
    const now = this.#clock.now();
    this.#remembered.delete(callId);
    this.#remembered.set(callId, { cause, at: now, history });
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
