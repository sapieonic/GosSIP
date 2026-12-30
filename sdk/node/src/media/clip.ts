import { BYTES_PER_MS } from './frames.js';

export interface ClipOptions {
  /**
   * How far ahead of play-out to send, in ms. Default 1000; 200 to 1500 are allowed. More rides out
   * longer stalls of the network or the event loop.
   */
  readonly leadMs?: number;
}

export type ClipOutcome =
  /**
   * The edge has played all of it. The caller heard it only if the call was not on hold: then the edge
   * plays on but sends nothing, and v1 does not say so (docs/media.md, "Hold").
   */
  | 'played'
  /** `clear` was sent on the socket (barge-in) while it was playing. */
  | 'cleared'
  /** You called {@link ClipPlayback.cancel}. */
  | 'cancelled'
  /** The socket dropped, or the call ended. */
  | 'ended'
  /** Not played: another clip is playing on this socket. */
  | 'busy';

export interface ClipResult {
  readonly outcome: ClipOutcome;
  /**
   * How much the edge has confirmed as played, in ms. Up to about half a second more may have been
   * heard. To go on after an interruption, play `clip.subarray(playedMs * 8)`.
   */
  readonly playedMs: number;
}

/** @internal What a clip's mark came to. */
export type MarkOutcome = 'played' | 'cleared';

/** @internal The part of a session a clip uses. */
export interface ClipPort {
  send(audio: Uint8Array): string;
  mark(n: number, settle: (outcome: MarkOutcome) => void): string;
  /** Now, or as soon as the socket has room. */
  clear(): void;
  queuedMs(): number;
  /** Bytes sent on the session, by anyone, that no echo has shown to be out of the edge's queue. */
  unconfirmedBytes(): number;
  finished(): void;
}

const CHUNK_BYTES = 100 * BYTES_PER_MS;
const MARK_EVERY_BYTES = 500 * BYTES_PER_MS;
const DEFAULT_LEAD_MS = 1_000;
const MIN_LEAD_MS = 200;
const MAX_LEAD_MS = 1_500;
/**
 * Never more than this without a mark coming back, other audio of the session included: the edge has
 * one queue for all of it. An estimate of time alone is not enough: if the
 * network stalls for 3 s and then delivers everything at once, a sender that kept to the clock
 * would overflow the edge's 2 s queue. Audio that is confirmed as played is certainly not in it.
 */
const MAX_UNCONFIRMED_BYTES = 1_800 * BYTES_PER_MS;
const MIN_WAIT_MS = 10;
const RETRY_MS = 50;

/**
 * A clip being played by `playClip`.
 *
 * The next piece is sent when the audio already sent is about to run out, reckoned from what was
 * sent and a monotonic clock, not by counting timer ticks. So late timers do not add up, however
 * long the clip.
 */
export class ClipPlayback {
  /** Resolves when the clip is over, whatever the reason. It never rejects. */
  readonly done: Promise<ClipResult>;

  readonly #port: ClipPort | undefined;
  readonly #clip: Uint8Array;
  readonly #leadMs: number;
  #resolve!: (result: ClipResult) => void;
  #timer: NodeJS.Timeout | undefined;
  #over = false;
  #sent = 0;
  #marked = 0;
  #confirmed = 0;
  #marks = 0;
  #echoes = 0;

  /** @internal Use `MediaSession.playClip`. */
  constructor(port: ClipPort | undefined, clip: Uint8Array, options: ClipOptions = {}) {
    this.#port = port;
    this.#clip = clip;
    const { leadMs = DEFAULT_LEAD_MS } = options;
    // playClip never throws, so what is not a number counts as not given.
    this.#leadMs = Number.isNaN(leadMs) ? DEFAULT_LEAD_MS : Math.min(MAX_LEAD_MS, Math.max(MIN_LEAD_MS, leadMs));
    this.done = new Promise((resolve) => {
      this.#resolve = resolve;
    });
  }

  /** @internal A clip that is over before it began. */
  static over(outcome: ClipOutcome): ClipPlayback {
    const playback = new ClipPlayback(undefined, new Uint8Array(0));
    playback.end(outcome);
    return playback;
  }

  get isOver(): boolean {
    return this.#over;
  }

  /**
   * Stops the clip and sends `clear`, so the part not played yet is not heard. The clear drops
   * everything queued on the socket, also other audio you sent. If the socket is too full for it, it
   * is sent as soon as there is room, and until then all else is refused with `backpressure`. No
   * effect once the clip is over.
   */
  cancel(): void {
    if (this.#over) return;
    this.end('cancelled');
    this.#port?.clear();
  }

  /** @internal */
  begin(): void {
    if (this.#clip.length === 0) this.end('played');
    else this.#pump();
  }

  /** @internal */
  end(outcome: ClipOutcome): void {
    if (this.#over) return;
    this.#over = true;
    clearTimeout(this.#timer);
    this.#port?.finished();
    this.#resolve({ outcome, playedMs: Math.floor(this.#confirmed / BYTES_PER_MS) });
  }

  /** Sends what may be sent now, and arranges to be called again when more may. */
  #pump(): void {
    const port = this.#port;
    if (!port) return;
    clearTimeout(this.#timer);
    // A send that fails calls the application's error listener, and that may cancel the clip.
    while (!this.#over) {
      if (this.#markIsDue() && !this.#mark(port)) return;
      const chunk = this.#clip.subarray(this.#sent, this.#sent + CHUNK_BYTES);
      if (chunk.length === 0) return; // All sent: the last mark's echo ends it.
      if (port.unconfirmedBytes() + chunk.length > MAX_UNCONFIRMED_BYTES) {
        // An echo makes room and brings us back here. Other audio may have come after our last mark.
        if (this.#echoes === this.#marks) this.#mark(port);
        return;
      }
      const early = port.queuedMs() + chunk.length / BYTES_PER_MS - this.#leadMs;
      if (early > 0) return this.#wait(Math.max(MIN_WAIT_MS, early));
      const result = port.send(chunk);
      // Not `queue_full`: the lead leaves room.
      if (result === 'backpressure') return this.#wait(RETRY_MS);
      if (result !== 'sent') return this.end('ended');
      this.#sent += chunk.length;
    }
  }

  /** Sends a mark. False if there is nothing more to do now. */
  #mark(port: ClipPort): boolean {
    const upTo = this.#sent;
    const result = port.mark(this.#marks + 1, (outcome) => this.#onMark(outcome, upTo));
    if (result === 'sent') {
      this.#marks++;
      this.#marked = upTo;
    } else if (result === 'backpressure') this.#wait(RETRY_MS);
    else this.end('ended');
    return result === 'sent';
  }

  #markIsDue(): boolean {
    // One before the clip, to learn when the audio already on its way has been played.
    if (this.#sent === 0 && this.#marks === 0 && (this.#port?.unconfirmedBytes() ?? 0) > 0) return true;
    const unmarked = this.#sent - this.#marked;
    return unmarked >= MARK_EVERY_BYTES || (unmarked > 0 && this.#sent === this.#clip.length);
  }

  #onMark(outcome: MarkOutcome, upTo: number): void {
    if (outcome === 'cleared') return this.end('cleared');
    if (this.#over) return;
    this.#echoes++;
    this.#confirmed = upTo;
    if (upTo === this.#clip.length) this.end('played');
    else this.#pump();
  }

  #wait(ms: number): void {
    this.#timer = setTimeout(() => this.#pump(), ms);
  }
}
