import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { MediaSession, type MediaErrorEvent } from '../../src/media/index.js';
import { EdgePlayout, markEcho, startFrame, stopFrame } from './support.js';

beforeEach(() => void vi.useFakeTimers());
afterEach(() => {
  expect(vi.getTimerCount()).toBe(0);
  vi.useRealTimers();
});

function open() {
  const edge = new EdgePlayout();
  const session = new MediaSession(edge.socket, { idleTimeoutMs: 1e9 });
  const errors: MediaErrorEvent[] = [];
  const marks = vi.fn();
  session.on('error', (e) => errors.push(e));
  session.on('mark', marks);
  edge.socket.receive(startFrame());
  return { edge, session, errors, marks };
}

describe('playClip', () => {
  it('plays a long clip in real time, whole, without a gap or an overflow', async () => {
    const t = open();
    const clip = Buffer.alloc(60_000 * 8 + 77, 0x55); // a minute, and an unfinished frame
    const begun = performance.now();
    let result: unknown;
    void t.session.playClip(clip).done.then((r) => (result = r));

    await vi.advanceTimersByTimeAsync(30_000);
    // Half way: sent what was played and the lead, no more.
    expect(t.edge.socket.audioBytes / 8).toBeGreaterThan(30_500);
    expect(t.edge.socket.audioBytes / 8).toBeLessThan(31_200);
    while (result === undefined) await vi.advanceTimersByTimeAsync(20);

    expect(result).toEqual({ outcome: 'played', playedMs: 60_009 });
    expect(performance.now() - begun).toBeGreaterThanOrEqual(60_000);
    expect(performance.now() - begun).toBeLessThanOrEqual(60_100);
    expect(t.edge.socket.audioBytes).toBe(clip.length);
    expect(t.edge).toMatchObject({ played: 3001, dropped: 0, silenceWhileBusy: 0 });
    expect(t.edge.maxQueue).toBeLessThanOrEqual(55);
    expect(t.marks).not.toHaveBeenCalled(); // The clip's own marks are not the application's.
    expect(t.errors).toEqual([]);
    t.edge.stop();
  });

  it('never overflows the edge when the network stalls and then delivers everything at once', async () => {
    const t = open();
    const playback = t.session.playClip(Buffer.alloc(20_000 * 8), { leadMs: 1500 });
    await vi.advanceTimersByTimeAsync(3000);
    t.edge.stalled = true;
    await vi.advanceTimersByTimeAsync(6000);
    t.edge.stalled = false;
    await vi.advanceTimersByTimeAsync(25_000);
    expect((await playback.done).outcome).toBe('played');
    expect(t.edge.dropped).toBe(0);
    expect(t.edge.played).toBe(1000);
    t.edge.stop();
  });

  it.each([
    ['audio sent just before it', 1900, 0],
    ['live audio that was never marked', 1000, 30_000],
  ])('leaves room at the edge for %s', async (_name, queuedMs, earlierMs) => {
    const t = open();
    for (let at = 0; at < earlierMs; at += 20) {
      t.session.sendAudio(Buffer.alloc(160));
      await vi.advanceTimersByTimeAsync(20);
    }
    t.session.sendAudio(Buffer.alloc(queuedMs * 8));
    const playback = t.session.playClip(Buffer.alloc(5000 * 8), { leadMs: 1500 });
    t.edge.stalled = true;
    await vi.advanceTimersByTimeAsync(3000);
    t.edge.stalled = false;
    await vi.advanceTimersByTimeAsync(9000);
    expect(await playback.done).toEqual({ outcome: 'played', playedMs: 5000 });
    expect(t.edge.dropped).toBe(0);
    expect(t.edge.played).toBe((earlierMs + queuedMs + 5000) / 20);
    t.edge.stop();
  });

  it('plays with the normal lead when the lead is not a number', async () => {
    const t = open();
    const playback = t.session.playClip(Buffer.alloc(3000 * 8), { leadMs: Number.NaN });
    await vi.advanceTimersByTimeAsync(5000);
    expect(await playback.done).toEqual({ outcome: 'played', playedMs: 3000 });
    expect(t.edge.dropped).toBe(0);
    t.edge.stop();
  });

  // A clip first sends a mark of its own if it does not know what is still in the edge's queue.
  it.each([['which leaves nothing to wait for', false], ['also when an older mark comes back after it', true]])(
    'starts at once after a clear, %s',
    async (_name, marked) => {
      const t = open();
      t.edge.stalled = true;
      t.session.sendAudio(Buffer.alloc(800 * 8));
      if (marked) t.session.sendMark('m');
      t.session.sendAudio(Buffer.alloc(800 * 8));
      t.session.clear();
      if (marked) t.edge.socket.receive(markEcho(2, 'm', true));
      const before = t.edge.socket.sent.length;
      t.session.playClip(Buffer.alloc(3000 * 8));
      expect(t.edge.socket.frames[before]).toMatchObject({ event: 'media' });
      t.edge.stop();
      await vi.advanceTimersByTimeAsync(0);
    },
  );

  it('goes on after live audio took its turn for a while', async () => {
    const t = open();
    const playback = t.session.playClip(Buffer.alloc(3000 * 8), { leadMs: 500 });
    // As fast as it is played, so there is never less than the lead in the queue. It is not marked.
    for (let i = 0; i < 200; i++) {
      expect(t.session.sendAudio(Buffer.alloc(160))).toBe('sent');
      await vi.advanceTimersByTimeAsync(20);
    }
    await vi.advanceTimersByTimeAsync(8000);
    expect(await playback.done).toEqual({ outcome: 'played', playedMs: 3000 });
    expect(t.edge.dropped).toBe(0);
    t.edge.stop();
  });

  it('does not send a burst after the event loop was blocked', async () => {
    const t = open();
    const playback = t.session.playClip(Buffer.alloc(10_000 * 8));
    await vi.advanceTimersByTimeAsync(2000);
    const before = t.edge.socket.audioBytes;
    // The clock moves 5 s without a timer running, then the timers run.
    vi.setSystemTime(Date.now() + 5000);
    const now = performance.now();
    const spy = vi.spyOn(performance, 'now').mockImplementation(() => now + 5000);
    await vi.advanceTimersByTimeAsync(100);
    expect(t.edge.socket.audioBytes - before).toBeLessThanOrEqual(1100 * 8);
    spy.mockRestore();
    playback.cancel();
    t.edge.stop();
  });

  it('can be cancelled: clears at once and sends nothing more', async () => {
    const t = open();
    const playback = t.session.playClip(Buffer.alloc(10_000 * 8));
    await vi.advanceTimersByTimeAsync(2100);
    playback.cancel();
    playback.cancel();
    const sent = t.edge.socket.audioBytes;
    const result = await playback.done;
    expect(result.outcome).toBe('cancelled');
    expect(result.playedMs).toBeGreaterThanOrEqual(1500);
    expect(result.playedMs).toBeLessThanOrEqual(2100);
    expect(result.playedMs % 500).toBe(0);
    await vi.advanceTimersByTimeAsync(2000);
    expect(t.edge.socket.audioBytes).toBe(sent);
    expect(t.edge.socket.of('clear')).toHaveLength(1);
    t.edge.stop();
  });

  it('sends the clear of a cancelled clip as soon as a full socket lets it', async () => {
    const t = open();
    const playback = t.session.playClip(Buffer.alloc(10_000 * 8));
    await vi.advanceTimersByTimeAsync(1000);
    t.edge.socket.bufferedAmount = 200_000;
    playback.cancel();
    expect((await playback.done).outcome).toBe('cancelled');
    const before = t.edge.socket.sent.length;
    // Nothing may get ahead of the clear, or it would be dropped as well.
    expect(t.session.sendAudio(Buffer.alloc(160))).toBe('backpressure');
    expect(t.session.sendMark('m')).toBe('backpressure');
    const next = t.session.playClip(Buffer.alloc(800));
    await vi.advanceTimersByTimeAsync(300);
    expect(t.edge.socket.sent).toHaveLength(before);

    t.edge.socket.bufferedAmount = 0;
    await vi.advanceTimersByTimeAsync(400);
    expect(t.edge.socket.frames[before]?.event).toBe('clear');
    expect(t.edge.socket.of('clear')).toHaveLength(1);
    expect((await next.done).outcome).toBe('played');
    t.edge.stop();
  });

  it('sends that clear before whatever the application sends next', async () => {
    const t = open();
    const playback = t.session.playClip(Buffer.alloc(10_000 * 8));
    t.edge.socket.bufferedAmount = 200_000;
    playback.cancel();
    const before = t.edge.socket.sent.length;
    t.edge.socket.bufferedAmount = 0;
    expect(t.session.sendAudio(Buffer.alloc(160))).toBe('sent');
    expect(t.edge.socket.frames.slice(before).map((f) => f.event)).toEqual(['clear', 'media']);
    await vi.advanceTimersByTimeAsync(200);
    expect(t.edge.socket.of('clear')).toHaveLength(1);
    t.edge.stop();
  });

  it.each<[string, (t: ReturnType<typeof open>) => void]>([
    ['the socket drops', (t) => t.edge.socket.drop()],
    ['the edge sends stop', (t) => t.edge.socket.receive(stopFrame(500))],
    ['the session is closed', (t) => t.session.close()],
  ])('forgets that clear when %s', async (_name, act) => {
    const t = open();
    const playback = t.session.playClip(Buffer.alloc(10_000 * 8));
    t.edge.socket.bufferedAmount = 200_000;
    playback.cancel();
    act(t);
    t.edge.socket.bufferedAmount = 0;
    await vi.advanceTimersByTimeAsync(200);
    expect(t.edge.socket.of('clear')).toHaveLength(0);
    t.edge.stop();
    await vi.advanceTimersByTimeAsync(0);
  });

  it('ends as cleared the moment the application clears, before any echo', async () => {
    const t = open();
    const playback = t.session.playClip(Buffer.alloc(10_000 * 8));
    await vi.advanceTimersByTimeAsync(1000);
    t.session.clear();
    expect(playback.isOver).toBe(true);
    const next = t.session.playClip(Buffer.alloc(800)); // The way is free for the next one.
    await vi.advanceTimersByTimeAsync(500);
    expect((await playback.done).outcome).toBe('cleared');
    expect((await next.done).outcome).toBe('played');
    t.edge.stop();
  });

  it('refuses a second clip, and accepts one when the first is over', async () => {
    const t = open();
    const first = t.session.playClip(Buffer.alloc(800));
    expect(await t.session.playClip(Buffer.alloc(800)).done).toEqual({ outcome: 'busy', playedMs: 0 });
    await vi.advanceTimersByTimeAsync(200);
    expect(await first.done).toEqual({ outcome: 'played', playedMs: 100 });
    const empty = t.session.playClip(Buffer.alloc(0));
    expect(await empty.done).toEqual({ outcome: 'played', playedMs: 0 });
    expect(t.session.playClip(Buffer.alloc(800)).isOver).toBe(false);
    t.edge.stop();
  });

  it.each<[string, (t: ReturnType<typeof open>) => void]>([
    ['the socket drops', (t) => t.edge.socket.drop()],
    ['the edge sends stop', (t) => t.edge.socket.receive(stopFrame(500))],
    ['the session is closed', (t) => t.session.close()],
  ])('ends when %s', async (_name, act) => {
    const t = open();
    const playback = t.session.playClip(Buffer.alloc(10_000 * 8));
    await vi.advanceTimersByTimeAsync(1100);
    act(t);
    expect(playback.isOver).toBe(true);
    expect((await playback.done).outcome).toBe('ended');
    playback.cancel(); // Harmless afterwards.
    t.edge.stop();
    await vi.advanceTimersByTimeAsync(0);
  });

  it('waits out a full socket and then carries on', async () => {
    const t = open();
    t.edge.socket.bufferedAmount = 200_000;
    const playback = t.session.playClip(Buffer.alloc(1600));
    await vi.advanceTimersByTimeAsync(500);
    expect(t.edge.socket.sent).toEqual([]);
    t.edge.socket.bufferedAmount = 0;
    await vi.advanceTimersByTimeAsync(500);
    expect(await playback.done).toEqual({ outcome: 'played', playedMs: 200 });
    t.edge.stop();
  });
});
