import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  MediaSession,
  type AudioEvent,
  type MediaCloseEvent,
  type MediaErrorEvent,
  type MediaSessionOptions,
  type MarkFrame,
} from '../../src/media/index.js';
import { schemaProblem } from './schema.js';
import { EdgePlayout, FakeSocket, audioFrame, fixture, markEcho, random, startFrame, stopFrame } from './support.js';

beforeEach(() => void vi.useFakeTimers());
afterEach(() => {
  // Whatever a test did, a session that has closed leaves nothing behind.
  expect(vi.getTimerCount()).toBe(0);
  vi.useRealTimers();
});

const flush = (): Promise<void> => vi.advanceTimersByTimeAsync(0).then(() => undefined);

function open(options?: MediaSessionOptions, start: Record<string, unknown> | null = startFrame()) {
  const socket = new FakeSocket();
  const session = new MediaSession(socket, options);
  const audio: AudioEvent[] = [];
  const marks: MarkFrame[] = [];
  const errors: MediaErrorEvent[] = [];
  const closes: MediaCloseEvent[] = [];
  const events: string[] = [];
  session.on('audio', (e) => audio.push(e));
  session.on('mark', (e) => marks.push(e));
  session.on('error', (e) => errors.push(e));
  session.on('close', (e) => closes.push(e));
  for (const name of ['start', 'audio', 'dtmf', 'mark', 'stop', 'close'] as const) {
    session.on(name, () => events.push(name));
  }
  if (start) socket.receive(start);
  return { socket, session, audio, marks, errors, closes, events, codes: () => errors.map((e) => e.code) };
}

describe('receiving', () => {
  it('delivers a whole call in order', async () => {
    const t = open();
    const dtmf = vi.fn();
    const stop = vi.fn();
    t.session.on('dtmf', dtmf);
    t.session.on('stop', stop);
    expect(t.session.start).toEqual(startFrame());

    t.socket.receive(audioFrame(2, 0, 0x11));
    t.socket.receive({ ...fixture('ws-dtmf'), sequence: 3 });
    t.session.sendMark('m');
    t.socket.receive(markEcho(4, 'm'));
    t.socket.receive(stopFrame(5));
    t.socket.drop(1000);

    expect(t.events).toEqual(['start', 'audio', 'dtmf', 'mark', 'stop', 'close']);
    expect(t.audio).toEqual([{ audio: Buffer.alloc(160, 0x11), sequence: 2, timestamp: 0, lostFrames: 0 }]);
    expect(dtmf).toHaveBeenCalledWith(expect.objectContaining({ digit: '5', duration_ms: 160 }));
    expect(stop).toHaveBeenCalledWith(expect.objectContaining({ reason: 'remote_hangup' }));
    expect(t.marks).toMatchObject([{ name: 'm', cleared: false }]);
    expect(t.closes).toEqual([{ code: 1000, stopped: true, unechoedMarks: [] }]);
    expect(t.errors).toEqual([]);
  });

  it('counts dropped audio by the gap in sequence, on whichever frame shows it', () => {
    const t = open();
    t.socket.receive(audioFrame(2));
    t.socket.receive(audioFrame(5)); // 3 and 4 lost
    t.session.sendMark('m');
    t.socket.receive(markEcho(8, 'm')); // 6 and 7 lost
    t.socket.receive(audioFrame(9));
    expect(t.audio.map((a) => a.lostFrames)).toEqual([0, 2, 2]);
    expect(t.session.stats.audioFramesLost).toBe(4);
    t.session.close();
    t.socket.drop();
  });

  it('does not take a frame it cannot read for lost audio', () => {
    const t = open();
    t.socket.receive(audioFrame(2));
    t.socket.receive({ event: 'hold', sequence: 3, timestamp: 20 });
    t.socket.receive({ ...fixture('ws-dtmf'), sequence: 4, digit: 'new' });
    t.socket.receive({ event: 'without a sequence' });
    t.socket.receive(audioFrame(5));
    t.socket.receive({ event: 'hold', sequence: 8 }); // 6 and 7 lost
    t.socket.receive(audioFrame(9));
    expect(t.audio.map((a) => a.lostFrames)).toEqual([0, 0, 2]);
    expect(t.session.stats).toMatchObject({ audioFramesLost: 2, messagesUnknown: 3 });
    t.socket.drop();
  });

  it('accepts a message as text, one buffer, an array of fragments, or an ArrayBuffer', () => {
    const t = open();
    const text = (n: number): string => JSON.stringify(audioFrame(n));
    t.socket.emit('message', text(2));
    t.socket.emit('message', Buffer.from(text(3)), false);
    t.socket.emit('message', [Buffer.from(text(4).slice(0, 50)), Buffer.from(text(4).slice(50))], false);
    t.socket.emit('message', new TextEncoder().encode(text(5)).buffer, false);
    t.socket.emit('message', new TextEncoder().encode(text(6)), false);
    expect(t.audio.map((a) => a.sequence)).toEqual([2, 3, 4, 5, 6]);
    t.socket.drop();
  });

  it('drops bad messages, says so without quoting them, and carries on', () => {
    const warn = vi.fn();
    const log = { debug: vi.fn(), info: vi.fn(), warn, error: vi.fn() };
    const t = open({ logger: log, maxMessageBytes: 4096 });
    t.socket.emit('message', Buffer.from(JSON.stringify(audioFrame(2))), true);
    t.socket.receive('{"secret-token"');
    t.socket.receive({ ...audioFrame(2), payload: 'secret-token' });
    t.socket.receive({ ...audioFrame(2), padding: 'secret-token'.repeat(1000) });
    t.socket.receive({ event: 'later', data: 'secret-token' });
    t.socket.receive(startFrame());
    expect(t.codes()).toEqual(['binary_message', 'invalid_frame', 'invalid_frame', 'message_too_large', 'duplicate_start']);
    expect(t.errors[2]?.detail).toBe('media: payload');
    expect(JSON.stringify([t.errors, warn.mock.calls])).not.toContain('secret-token');
    expect(warn).toHaveBeenCalledTimes(4); // once per kind
    expect(t.events).toEqual(['start']); // the duplicate is not delivered

    t.socket.receive(audioFrame(2));
    expect(t.audio).toHaveLength(1);
    expect(t.session.stats).toMatchObject({ messagesReceived: 8, messagesInvalid: 5, messagesUnknown: 1 });
    t.socket.drop();
  });

  it('ignores frames before start and after stop', () => {
    const t = open({}, null);
    t.socket.receive(audioFrame(2));
    expect(t.session.sendAudio(Buffer.alloc(160))).toBe('not_started');
    t.socket.receive(startFrame());
    t.socket.receive(stopFrame(2));
    t.socket.receive(audioFrame(3));
    t.socket.receive(stopFrame(4));
    expect(t.events).toEqual(['start', 'stop']);
    expect(t.codes()).toEqual(['frame_before_start', 'frame_after_stop', 'frame_after_stop']);
    t.socket.drop(1000);
  });

  it('closes a socket whose start is invalid or never comes', async () => {
    const bad = open({}, startFrame({ media_format: { encoding: 'audio/x-mulaw' } }));
    expect(bad.errors).toMatchObject([{ code: 'invalid_start', detail: 'media_format' }]);
    expect(bad.socket.closedWith?.code).toBe(1008);
    const silent = open({ startTimeoutMs: 3000 }, null);
    await vi.advanceTimersByTimeAsync(3000);
    expect(silent.codes()).toEqual(['start_timeout']);
    expect(silent.socket.closedWith?.code).toBe(1008);
    expect(silent.closes).toEqual([{ code: 1008, stopped: false, unechoedMarks: [] }]);
  });

  it('survives any message sequence without throwing or growing', () => {
    const next = random(99);
    const good = [startFrame(), audioFrame(2), markEcho(3, 'x'), stopFrame(9), { event: 'new' }, fixture('ws-dtmf')];
    for (let run = 0; run < 200; run++) {
      const t = open({}, null);
      for (let i = 0; i < 50; i++) {
        const roll = next();
        if (roll < 0.7) t.socket.receive(good[Math.floor(next() * good.length)]);
        else if (roll < 0.8) t.socket.emit('message', Buffer.from([next() * 256]), next() < 0.5);
        else if (roll < 0.9) t.socket.receive('x'.repeat(next() * 100));
        else if (roll < 0.95) t.session.sendMark(`m${i}`);
        else t.session.sendAudio(Buffer.alloc(next() * 400));
      }
      t.socket.drop();
      expect(t.events.filter((e) => e === 'start').length).toBeLessThanOrEqual(1);
      expect(t.events.filter((e) => e === 'stop').length).toBeLessThanOrEqual(1);
      expect(t.closes).toHaveLength(1);
    }
  });
});

describe('sending', () => {
  it('sends up to 2 s at once, and every frame passes the strict schema', () => {
    const t = open();
    const audio = Buffer.from(Array.from({ length: 16_000 }, (_, i) => i % 256));
    expect(t.session.sendAudio(audio)).toBe('sent');
    expect(t.session.sendMark('m')).toBe('sent');
    expect(t.session.clear()).toBe('sent');
    const [media] = t.socket.of('media');
    expect(Buffer.from(media?.payload as string, 'base64')).toEqual(audio);
    expect(schemaProblem('ws-media.json#/$defs/from_consumer', media)).toBeUndefined();
    expect(schemaProblem('ws-mark.json#/$defs/from_consumer', t.socket.of('mark')[0])).toBeUndefined();
    expect(schemaProblem('ws-clear.json', t.socket.of('clear')[0])).toBeUndefined();
    t.socket.drop();
  });

  it('refuses audio whose beginning the edge would drop', () => {
    const t = open();
    expect(t.session.sendAudio(Buffer.alloc(16_001))).toBe('too_large');
    expect(t.session.sendAudio(Buffer.alloc(48_000))).toBe('too_large');
    expect(t.socket.sent).toEqual([]);
    expect(t.session.queuedMs).toBe(0);
    t.socket.drop();
  });

  it('refuses what cannot be sent, with a reason and without throwing', async () => {
    const t = open();
    expect(t.session.sendAudio(Buffer.alloc(0))).toBe('empty');
    expect(t.session.sendAudio(Buffer.alloc(100_000))).toBe('too_large');
    expect(t.session.sendMark('')).toBe('invalid');
    expect(t.session.sendMark('gossip-sdk:clip:1:1')).toBe('invalid');
    expect(t.socket.sent).toEqual([]);

    // The socket is closing, but its close event has not come yet.
    t.socket.readyState = 2;
    expect(t.session.sendAudio(Buffer.alloc(160))).toBe('closed');
    t.socket.drop();
    expect(t.session.sendAudio(Buffer.alloc(160))).toBe('closed');
    expect(t.session.sendMark('m')).toBe('closed');
    expect(t.session.clear()).toBe('closed');
    expect((await t.session.playClip(Buffer.alloc(160)).done).outcome).toBe('ended');
  });

  it('reports a send that throws in the library as closed', () => {
    const t = open();
    t.socket.send = () => {
      throw new Error('EPIPE');
    };
    expect(t.session.sendAudio(Buffer.alloc(160))).toBe('closed');
    expect(t.codes()).toEqual(['socket_error']);
    t.socket.drop();
  });

  it('refuses audio while the socket is backed up, but lets a clear through', () => {
    const t = open({ maxBufferedBytes: 10_000 });
    t.socket.bufferedAmount = 9_900;
    expect(t.session.sendAudio(Buffer.alloc(160))).toBe('backpressure');
    expect(t.session.clear()).toBe('sent');
    expect(t.session.sendMark('m')).toBe('sent');
    t.socket.bufferedAmount = 20_001;
    expect(t.session.clear()).toBe('backpressure');
    t.socket.bufferedAmount = 0;
    expect(t.session.sendAudio(Buffer.alloc(160))).toBe('sent');
    expect(t.session.stats).toMatchObject({ audioBytesRefused: 160, audioBytesSent: 160 });
    t.socket.drop();
  });

  it('keeps within the 128 marks the edge holds', () => {
    const t = open();
    for (let i = 0; i < 128; i++) expect(t.session.sendMark(`m${i}`)).toBe('sent');
    expect(t.session.sendMark('one too many')).toBe('backpressure');
    t.socket.receive(markEcho(2, 'm0'));
    expect(t.session.sendMark('now it fits')).toBe('sent');
    t.socket.drop();
    expect(t.closes[0]?.unechoedMarks).toHaveLength(128);
  });

  it('estimates what is still unplayed, and refuses what the edge could only keep by dropping it', async () => {
    const t = open();
    const send = (ms: number) => t.session.sendAudio(Buffer.alloc(ms * 8));
    expect(send(1000)).toBe('sent');
    expect(t.session.queuedMs).toBeCloseTo(1000);
    await vi.advanceTimersByTimeAsync(400);
    expect(t.session.queuedMs).toBeCloseTo(600);
    expect(send(1420)).toBe('queue_full');
    expect(send(1400)).toBe('sent');
    expect(send(20)).toBe('queue_full');
    expect(t.session.queuedMs).toBeCloseTo(2000); // A refusal changes nothing.
    expect(t.session.stats).toMatchObject({ audioBytesSent: 2400 * 8, audioBytesRefused: 1440 * 8 });
    await vi.advanceTimersByTimeAsync(20);
    expect(send(20)).toBe('sent');

    // A clear makes room at once.
    expect(send(2000)).toBe('queue_full');
    t.session.clear();
    expect(t.session.queuedMs).toBe(0);
    expect(send(2000)).toBe('sent');
    expect(t.socket.of('media')).toHaveLength(4);
    expect(t.errors).toEqual([]);
    t.socket.drop();
  });

  it('takes exactly 2 s in pieces of any size: their fractions of a millisecond do not add up to a refusal', async () => {
    const t = open({ idleTimeoutMs: 1e9 });
    const next = random(37);
    for (const size of [37, 111, 480, 1023]) {
      for (let run = 0; run < 25; run++) {
        await vi.advanceTimersByTimeAsync(next() * 5_000);
        t.session.clear();
        for (let left = 16_000; left > 0; left -= size) {
          expect(t.session.sendAudio(Buffer.alloc(Math.min(left, size)))).toBe('sent');
        }
        expect(t.session.sendAudio(Buffer.alloc(16))).toBe('queue_full');
      }
    }
    t.socket.drop();
  });

  it('never refuses audio for which the edge has room, whatever was sent before', async () => {
    const next = random(815);
    for (let run = 0; run < 40; run++) {
      const edge = new EdgePlayout();
      const session = new MediaSession(edge.socket, { idleTimeoutMs: 1e9 });
      edge.socket.receive(startFrame());
      const seen = new Set<string>();
      for (let step = 0; step < 60; step++) {
        const roll = next();
        if (roll < 0.7) {
          const audio = Buffer.alloc(1 + Math.floor(next() ** 2 * 16_000));
          const result = session.sendAudio(audio);
          seen.add(result);
          // One frame of slack: the edge plays in steps of 20 ms, the estimate falls steadily.
          if (result === 'queue_full') expect(Math.ceil(audio.length / 160)).toBeGreaterThanOrEqual(100 - edge.queued - 1);
        } else if (roll < 0.75) session.clear();
        else if (roll < 0.8) session.sendMark(`${run}-${step}`);
        else await vi.advanceTimersByTimeAsync(next() * 900);
      }
      expect(seen).toEqual(new Set(['sent', 'queue_full']));
      expect(edge.dropped).toBe(0);
      edge.stop();
    }
  });

  it('counts the silence the edge adds before a mark', () => {
    const t = open();
    t.session.sendAudio(Buffer.alloc(80)); // 10 ms, then padded to 20
    t.session.sendMark('m');
    expect(t.session.queuedMs).toBeCloseTo(20);
    t.socket.drop();
  });
});

describe('closing', () => {
  it('ends once when closed locally, delivering nothing more', async () => {
    const t = open();
    t.session.sendMark('m');
    t.session.close();
    t.session.close();
    t.socket.receive(audioFrame(2));
    expect(t.session.isLive).toBe(false);
    await flush();
    expect(t.socket.closedWith?.code).toBe(1000);
    expect(t.events).toEqual(['start', 'close']);
    expect(t.closes).toEqual([{ code: 1000, stopped: false, unechoedMarks: ['m'] }]);
  });

  it('drops the connection when the close handshake is not answered', async () => {
    const t = open({ closeTimeoutMs: 2000 });
    t.socket.answersClose = false;
    t.session.close();
    await vi.advanceTimersByTimeAsync(2000);
    expect(t.socket.terminated).toBe(true);
    expect(t.closes).toHaveLength(1);
  });

  it('drops the connection when the edge does not close after stop', async () => {
    const t = open();
    t.socket.receive(stopFrame(2));
    await vi.advanceTimersByTimeAsync(5000);
    expect(t.socket.terminated).toBe(true);
    expect(t.closes).toEqual([{ code: 1006, stopped: true, unechoedMarks: [] }]);
  });

  it('survives a close code the library refuses', () => {
    const t = open();
    t.socket.close = () => {
      throw new TypeError('First argument must be a valid error code number');
    };
    t.session.close(42);
    expect(t.closes).toHaveLength(1);
  });

  it('survives socket errors, also after the close', () => {
    const t = open();
    t.socket.emit('error', new Error('reset'));
    t.socket.drop();
    expect(() => t.socket.emit('error', new Error('late'))).not.toThrow();
    expect(t.codes()).toEqual(['socket_error']);
    expect(t.closes).toHaveLength(1);
  });

  it('reports a socket that was closed before the session was created', async () => {
    const socket = new FakeSocket();
    socket.readyState = 3;
    const closed = vi.fn();
    new MediaSession(socket).on('close', closed);
    await flush();
    expect(closed).toHaveBeenCalledTimes(1);
  });

  it('pings, and drops a socket that has gone silent', async () => {
    const t = open();
    await vi.advanceTimersByTimeAsync(10_000);
    expect(t.socket.pings).toBe(2);
    t.socket.emit('pong');
    await vi.advanceTimersByTimeAsync(10_000);
    expect(t.closes).toEqual([]);
    t.socket.emit('ping'); // The edge's own pings count: on hold there is nothing else.
    await vi.advanceTimersByTimeAsync(10_000);
    expect(t.closes).toEqual([]);
    await vi.advanceTimersByTimeAsync(5_000);
    expect(t.codes()).toEqual(['idle_timeout']);
    expect(t.socket.terminated).toBe(true);
    expect(t.closes).toEqual([{ code: 1006, stopped: false, unechoedMarks: [] }]);
  });
});

describe('listeners', () => {
  it('contains a listener that throws or rejects', async () => {
    const t = open();
    const later = vi.fn();
    t.session.on('audio', () => {
      throw new Error('bug');
    });
    t.session.on('audio', async () => Promise.reject(new Error('async bug')));
    t.session.on('audio', later);
    t.socket.receive(audioFrame(2));
    await flush();
    expect(later).toHaveBeenCalledTimes(1);
    expect(t.errors).toMatchObject([
      { code: 'listener_error', detail: 'listener for audio failed' },
      { code: 'listener_error' },
    ]);
    expect((t.errors[0]?.cause as Error).message).toBe('bug');
    t.socket.drop();
  });

  it('contains an error listener that throws', () => {
    const error = vi.fn();
    const t = open({ logger: { debug: vi.fn(), info: vi.fn(), warn: vi.fn(), error } });
    t.session.on('error', () => {
      throw new Error('bug in the bug handler');
    });
    t.socket.receive('junk');
    expect(error).toHaveBeenCalledTimes(1);
    t.socket.drop();
  });

  it('contains a logger that throws', () => {
    const fail = (): never => {
      throw new Error('disk full');
    };
    const t = open({ logger: { debug: fail, info: fail, warn: fail, error: fail } });
    expect(() => t.socket.receive('junk')).not.toThrow();
    expect(t.codes()).toEqual(['invalid_frame']);
    t.socket.receive(audioFrame(2));
    expect(t.audio).toHaveLength(1);
    t.socket.drop();
  });

  it('removes a listener added with once', () => {
    const t = open({}, null);
    const listener = vi.fn();
    t.session.once('start', listener);
    t.session.off('start', listener);
    t.socket.receive(startFrame());
    expect(listener).not.toHaveBeenCalled();
    t.socket.drop();
  });

  it('can be removed, also while an event is delivered', () => {
    const t = open();
    const always = vi.fn();
    const once = vi.fn();
    t.session.once('audio', once);
    const remove: () => void = t.session.on('audio', () => remove());
    t.session.on('audio', always);
    t.socket.receive(audioFrame(2));
    t.socket.receive(audioFrame(3));
    t.session.off('audio', always);
    t.session.off('audio', always);
    t.socket.receive(audioFrame(4));
    expect(once).toHaveBeenCalledTimes(1);
    expect(always).toHaveBeenCalledTimes(2);
    t.socket.drop();
  });
});
