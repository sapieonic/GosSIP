import { EventEmitter } from 'node:events';
import { ALAW_SILENCE, FRAME_BYTES, type DtmfDigit, type KnownStopReason, type StartFrame } from '../media/frames.js';
import type { MediaSocket } from '../media/socket.js';
import { newId } from './fake-edge.js';

type Received = { event: 'media'; payload: string } | { event: 'mark'; name: string } | { event: 'clear' };
type Mark = { name: string; timer: NodeJS.Timeout };

/** The application's end of a media WebSocket, without a network. */
class FakeMediaSocket extends EventEmitter implements MediaSocket {
  readyState = 1;
  readonly bufferedAmount = 0;

  constructor(readonly onText: (text: string) => void) {
    super();
  }
  send(text: string): void {
    if (this.readyState !== 1) throw new Error('WebSocket is not open');
    this.onText(text);
  }
  ping(): void {
    queueMicrotask(() => this.emit('pong'));
  }
  close(code = 1005): void {
    if (this.readyState > 1) return;
    this.readyState = 2;
    queueMicrotask(() => this.closed(code));
  }
  closed(code: number): void {
    if (this.readyState === 3) return;
    this.readyState = 3;
    this.emit('close', code);
  }
}

/**
 * The edge's side of one call's audio, for tests of your media code without an edge or a network.
 *
 * It plays what you send in real time, so marks come back when the edge would send them (use your test
 * framework's fake timers to go faster), and it holds marks over to the next socket. It does not connect
 * again by itself, does not drop audio, and adds none: the caller is heard when you call `speak`.
 */
export class FakeMedia {
  readonly #start: StartFrame;
  #socket: FakeMediaSocket | undefined;
  #sequence = 0;
  #timestamp = 0;
  #heard: Buffer[] = [];
  #playoutEnds = 0;
  /** Not echoed yet, with the timers that will do it. */
  #marks: Mark[] = [];

  /** @param start What `start` shall say, for example `stream_params`. */
  constructor(start: Partial<StartFrame> = {}) {
    this.#start = {
      event: 'start',
      sequence: 1,
      timestamp: 0,
      stream_id: '',
      call_id: newId('call'),
      consumer: 'voice-core',
      direction: 'outbound',
      from: '+918055500000',
      to: '+918055500001',
      did: null,
      trunk_id: 'main',
      client_ref: null,
      codec: 'pcma',
      media_format: { encoding: 'audio/x-alaw', sample_rate: 8000, channels: 1, frame_ms: 20 },
      stream_params: {},
      record: false,
      ...start,
    };
  }

  get callId(): string {
    return this.#start.call_id;
  }

  /** False before `connect`, and once either side has closed the socket. */
  get isConnected(): boolean {
    return this.#socket?.readyState === 1;
  }

  /** All audio you have sent, on every socket, also what a `clear` dropped. */
  get heard(): Buffer {
    return Buffer.concat(this.#heard);
  }

  /** Opens a socket, hands it to `registry` and sends `start`: a resumed one from the second time on. */
  connect(registry: { accept(socket: MediaSocket): unknown }): void {
    this.drop();
    const previous = this.#start.stream_id;
    const resumed = previous ? { resumed: true, previous_stream_id: previous } : {};
    Object.assign(this.#start, { stream_id: newId('call').replace('call', 'str') }, resumed);
    this.#sequence = 0;
    this.#playoutEnds = 0;
    const heldOver = this.#marks.splice(0);
    const socket = new FakeMediaSocket((text) => this.#receive(JSON.parse(text) as Received));
    socket.once('close', () => this.#marks.forEach(({ timer }) => clearTimeout(timer)));
    this.#socket = socket;
    registry.accept(socket);
    this.#send(this.#start);
    this.#echo(heldOver, true);
  }

  /** The caller says this. Sent at once, as 20 ms frames; the last one is filled up with silence. */
  speak(alaw: Uint8Array): void {
    for (let at = 0; at < alaw.length; at += FRAME_BYTES) {
      const frame = Buffer.alloc(FRAME_BYTES, ALAW_SILENCE);
      frame.set(alaw.subarray(at, at + FRAME_BYTES));
      this.#send({ event: 'media', payload: frame.toString('base64') });
      this.#timestamp += 20;
    }
  }

  /** The caller presses a key. */
  press(digit: DtmfDigit, durationMs = 100): void {
    this.#send({ event: 'dtmf', digit, duration_ms: durationMs });
  }

  /** The other side had the call on hold for so long: all that is seen of it is a jump in `timestamp`. */
  hold(ms: number): void {
    this.#timestamp += ms;
  }

  /** The connection breaks. The call goes on: `connect` again, or do not and see what happens. */
  drop(): void {
    this.#socket?.closed(1006);
  }

  /** The call ends: `stop`, then the close. Your callback handler is not called. */
  hangup(reason: KnownStopReason = 'remote_hangup'): void {
    this.#send({ event: 'stop', reason });
    this.#socket?.close(1000);
  }

  #send(frame: object): void {
    if (!this.isConnected) throw new Error('FakeMedia: no socket');
    const text = JSON.stringify({ ...frame, sequence: ++this.#sequence, timestamp: this.#timestamp });
    this.#socket?.emit('message', Buffer.from(text), false);
  }

  #receive(frame: Received): void {
    const now = performance.now();
    if (frame.event === 'media') {
      const audio = Buffer.from(frame.payload, 'base64');
      this.#heard.push(audio);
      this.#playoutEnds = Math.max(now, this.#playoutEnds) + audio.length / 8;
    } else if (frame.event === 'mark') {
      const played = (): void => this.#echo(this.#marks.splice(0, 1), false);
      this.#marks.push({ name: frame.name, timer: setTimeout(played, Math.max(0, this.#playoutEnds - now)) });
    } else {
      this.#playoutEnds = 0;
      const dropped = this.#marks.splice(0);
      // As from the network: not while the application is still in clear().
      queueMicrotask(() => this.#echo(dropped, true));
    }
  }

  #echo(marks: Mark[], cleared: boolean): void {
    for (const { name, timer } of marks) {
      clearTimeout(timer);
      if (this.isConnected) this.#send({ event: 'mark', name, cleared });
    }
  }
}

