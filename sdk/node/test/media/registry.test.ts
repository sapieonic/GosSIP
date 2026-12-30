import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  MediaCallRegistry,
  type MediaCall,
  type MediaCallEnded,
  type MediaCallRegistryOptions,
  type OrphanStream,
} from '../../src/media/index.js';
import {
  CALL_A,
  CALL_B,
  FakeSocket,
  audioFrame,
  markEcho,
  random,
  resumedFrame,
  startFrame,
  stopFrame,
  streamId,
} from './support.js';

beforeEach(() => void vi.useFakeTimers());
afterEach(() => {
  expect(vi.getTimerCount()).toBe(0);
  vi.useRealTimers();
});

const settle = async (): Promise<void> => {
  await vi.advanceTimersByTimeAsync(0);
};

function setup(options?: MediaCallRegistryOptions) {
  const registry = new MediaCallRegistry(options);
  const calls: MediaCall[] = [];
  const ended: MediaCallEnded[] = [];
  const orphans: OrphanStream[] = [];
  /** Everything the application sees of its calls, in order. */
  const seen: string[] = [];
  registry.on('call', (call) => {
    calls.push(call);
    seen.push('call');
    call.on('audio', (e) => seen.push(`audio ${e.timestamp}`));
    call.on('mark', (e) => seen.push(`mark ${e.name} ${e.cleared ? 'cleared' : 'played'} ${e.source}`));
    call.on('interrupted', (e) => seen.push(`interrupted ${e.closeCode}`));
    call.on('resumed', (e) => seen.push(`resumed ${e.start.stream_id}`));
    call.on('ended', (e) => seen.push(`ended ${e.cause}`));
  });
  registry.on('ended', (e) => ended.push(e));
  registry.on('orphan', (e) => orphans.push(e));
  const connect = (start?: Record<string, unknown>): FakeSocket => {
    const socket = new FakeSocket();
    registry.accept(socket);
    if (start) socket.receive(start);
    return socket;
  };
  return { registry, calls, ended, orphans, seen, connect };
}

describe('a call on one socket', () => {
  it('goes from start to stop', async () => {
    const t = setup();
    const socket = t.connect(startFrame());
    const call = t.registry.get(CALL_A);
    expect(call).toBe(t.calls[0]);
    expect(call?.start.stream_params).toEqual(startFrame().stream_params);
    expect(call?.sendAudio(Buffer.alloc(160))).toBe('sent');
    expect(call?.queuedMs).toBeCloseTo(20);
    socket.receive(audioFrame(2, 0));
    socket.receive(stopFrame(3, 'max_duration'));
    socket.drop(1000);
    expect(t.seen).toEqual(['call', 'audio 0', 'ended stop']);
    expect(t.ended).toEqual([{ callId: CALL_A, cause: 'stop', reason: 'max_duration', call }]);
    expect(t.registry.size).toBe(0);
    expect(call?.isEnded).toBe(true);
    expect(call?.sendAudio(Buffer.alloc(160))).toBe('closed');
    await settle();
  });

  it('keeps calls apart', async () => {
    const t = setup();
    const a = t.connect(startFrame());
    const b = t.connect(startFrame({ call_id: CALL_B, stream_id: streamId(50) }));
    a.receive(stopFrame(2));
    b.receive(audioFrame(2, 40));
    expect(t.registry.size).toBe(1);
    expect(t.ended.map((e) => e.callId)).toEqual([CALL_A]);
    expect(t.seen).toContain('audio 40');
    t.registry.hangup(CALL_B);
    a.drop(1000);
    await settle();
  });

  it('passes on faults, before start through the registry and after it through the call', async () => {
    const t = setup();
    const early = vi.fn();
    const late = vi.fn();
    t.registry.on('error', early);
    const socket = t.connect();
    socket.receive('junk');
    socket.receive(startFrame());
    t.calls[0]?.on('error', late);
    socket.receive('junk');
    expect(early).toHaveBeenCalledTimes(1);
    expect(late).toHaveBeenCalledTimes(1);
    t.registry.close();
    await settle();
  });
});

describe('reconnects', () => {
  it('adds up the figures of all sockets', () => {
    const t = setup({ maxBufferedBytes: 10_000 });
    const first = t.connect(startFrame());
    const call = t.calls[0]!;
    first.receive(audioFrame(4)); // 2 lost
    call.sendAudio(Buffer.alloc(800));
    first.bufferedAmount = 9_999;
    expect(call.bufferedAmount).toBe(9_999);
    call.sendAudio(Buffer.alloc(160));
    const one = { messagesReceived: 2, audioFramesLost: 2, audioBytesSent: 800, audioBytesRefused: 160 };
    expect(call.stats).toMatchObject(one);
    first.drop();
    expect(call.stats).toMatchObject(one);
    expect(call.bufferedAmount).toBe(0);

    const second = t.connect(resumedFrame(2));
    second.receive('{');
    call.sendAudio(Buffer.alloc(160));
    const both = { messagesReceived: 4, messagesInvalid: 1, messagesUnknown: 0, audioFramesLost: 2, audioBytesSent: 960, audioBytesRefused: 160 };
    expect(call.stats).toEqual(both);
    second.receive(stopFrame(2));
    expect(call.stats).toEqual({ ...both, messagesReceived: 5 });
    second.drop(1000);
  });

  it('moves the call to the new socket and says what was lost', async () => {
    const t = setup();
    const first = t.connect(startFrame());
    const call = t.calls[0] as MediaCall;
    call.sendAudio(Buffer.alloc(1600));
    call.sendMark('one');
    call.sendMark('two');
    first.receive(markEcho(2, 'one'));
    first.drop(1001);
    expect(call.isConnected).toBe(false);
    expect(call.sendAudio(Buffer.alloc(160))).toBe('closed');
    expect((await call.playClip(Buffer.alloc(160)).done).outcome).toBe('ended');

    await vi.advanceTimersByTimeAsync(9_000);
    const second = t.connect(resumedFrame(2));
    expect(call.isConnected).toBe(true);
    expect(call.sendMark('three')).toBe('sent');
    // The edge echoes the mark it still held. The application has been told already.
    second.receive(markEcho(2, 'two', true, 2000));
    second.receive(audioFrame(3, 2000));
    second.receive(markEcho(4, 'three'));
    expect(t.seen).toEqual([
      'call',
      'mark one played edge',
      'mark two cleared sdk',
      'interrupted 1001',
      `resumed ${streamId(2)}`,
      'audio 2000',
      'mark three played edge',
    ]);
    expect(t.registry.size).toBe(1);
    await vi.advanceTimersByTimeAsync(10_000);
    expect(t.ended).toEqual([]); // The grace timer is gone.
    second.receive(stopFrame(5));
    second.drop(1000);
    expect(t.ended).toHaveLength(1);
  });

  it('takes over from a socket that still looks open', async () => {
    const t = setup();
    const first = t.connect(startFrame());
    t.calls[0]?.sendMark('m');
    const second = t.connect(resumedFrame(2));
    expect(first.closedWith?.code).toBe(1000);
    first.receive(audioFrame(2, 20)); // Late, on the old socket.
    second.receive(markEcho(2, 'm', true, 2000));
    second.receive(audioFrame(3, 2000));
    await settle();
    expect(t.seen).toEqual([
      'call',
      'mark m cleared sdk',
      'interrupted 1006',
      `resumed ${streamId(2)}`,
      'audio 2000',
    ]);
    second.receive(stopFrame(4));
    second.drop(1000);
  });

  it('refuses an older socket that arrives after a newer one', async () => {
    const t = setup();
    // The first two upgrades were verified slowly, so the third socket is seen first.
    const third = t.connect(resumedFrame(3));
    for (const start of [startFrame(), resumedFrame(2), resumedFrame(3)]) {
      expect(t.connect(start).closedWith?.code).toBe(1000);
    }
    third.receive(audioFrame(2, 3000));
    expect(t.seen).toEqual(['call', 'audio 3000']);
    // Also while the call is waiting for a socket.
    third.drop();
    expect(t.connect(resumedFrame(2)).closedWith?.code).toBe(1000);
    const fourth = t.connect(resumedFrame(4));
    expect(t.seen.at(-1)).toBe(`resumed ${streamId(4)}`);
    fourth.receive(stopFrame(2));
    fourth.drop(1000);
    await settle();
  });

  it('follows the call when a socket in between was never seen here', async () => {
    const t = setup();
    t.connect(startFrame()).drop();
    const third = t.connect(resumedFrame(3));
    expect(t.seen.at(-1)).toBe(`resumed ${streamId(3)}`);
    third.receive(stopFrame(2));
    third.drop(1000);
    await settle();
  });

  it('takes over a call from before this process, with its marks', async () => {
    const t = setup();
    const socket = t.connect(resumedFrame(2));
    expect(t.calls[0]?.start.resumed).toBe(true);
    socket.receive(markEcho(2, 'from the other process', true));
    socket.receive(markEcho(3, 'gossip-sdk:clip:1:1', true));
    expect(t.seen).toEqual(['call', 'mark from the other process cleared edge']);
    socket.receive(stopFrame(4));
    socket.drop(1000);
    await settle();
  });

  it('gives a reused mark name its own echo', async () => {
    const t = setup();
    t.connect(startFrame());
    const call = t.calls[0] as MediaCall;
    call.sendMark('again');
    const second = t.connect(resumedFrame(2));
    call.sendMark('again');
    second.receive(markEcho(2, 'again', true, 2000)); // the one from before
    second.receive(audioFrame(3, 2000));
    second.receive(markEcho(4, 'again', false, 2020)); // the new one
    expect(t.seen.filter((s) => s.startsWith('mark'))).toEqual(['mark again cleared sdk', 'mark again played edge']);
    second.receive(stopFrame(5));
    second.drop(1000);
    await settle();
  });

  it.each([
    ['with audio in between', true],
    ['on hold, when no audio comes', false],
  ])('knows the echo of a new mark from one held over, %s', async (_name, audio) => {
    const t = setup();
    t.connect(startFrame());
    const call = t.calls[0] as MediaCall;
    call.sendMark('again'); // lost on the way, so the edge holds nothing over
    const second = t.connect(resumedFrame(2));
    call.sendMark('again');
    if (audio) second.receive(audioFrame(2, 2000));
    second.receive(markEcho(audio ? 3 : 2, 'again', false, 2020));
    expect(t.seen.at(-1)).toBe('mark again played edge');
    second.receive(stopFrame(4));
    second.drop(1000);
    await settle();
  });

  describe('a mark sent again at once, whose echo has the time of the start frame too', () => {
    // The edge echoes a mark with nothing queued before it, or a cleared one, without waiting for its
    // next 20 ms tick. So neither the time nor the order says which echo is which.
    const again = async (held: boolean, send: (call: MediaCall) => void, cleared: boolean): Promise<string[]> => {
      const t = setup();
      t.connect(startFrame());
      const call = t.calls[0] as MediaCall;
      call.sendMark('again');
      const second = t.connect(resumedFrame(2));
      send(call);
      let sequence = 2;
      if (held) second.receive(markEcho(sequence++, 'again', true, 2000));
      second.receive(markEcho(sequence++, 'again', cleared, 2000));
      const seen = t.seen.filter((s) => s.startsWith('mark')).slice(1);
      second.receive(stopFrame(sequence));
      second.drop(1000);
      await settle();
      expect(t.seen.filter((s) => s.startsWith('mark')).slice(1)).toEqual(seen);
      return seen;
    };

    it.each([
      ['held over as well', true],
      ['not held over', false],
    ])('is reported once, with the old one %s', async (_name, held) => {
      expect(await again(held, (call) => call.sendMark('again'), false)).toEqual(['mark again played edge']);
      const cleared = (call: MediaCall): void => {
        call.sendAudio(Buffer.alloc(8000));
        call.sendMark('again');
        call.clear();
      };
      expect(await again(held, cleared, true)).toEqual(['mark again cleared edge']);
    });
  });

  it('does not mix up the clips of two sockets', async () => {
    const t = setup();
    const first = t.connect(startFrame());
    const call = t.calls[0] as MediaCall;
    call.playClip(Buffer.alloc(8000));
    const second = new FakeSocket();
    let repeated: Promise<unknown> | undefined;
    call.on('resumed', () => (repeated = call.playClip(Buffer.alloc(800)).done));
    t.registry.accept(second);
    second.receive(resumedFrame(2));
    // The edge held these over. They are about the first clip, which was not heard to the end.
    const held = first.of('mark').map((m) => m.name as string);
    expect(held.length).toBeGreaterThan(0);
    held.forEach((name, i) => second.receive(markEcho(i + 2, name, true, 2000)));
    second.receive(markEcho(10, second.of('mark').at(-1)?.name as string, false, 2100));
    expect(await repeated).toEqual({ outcome: 'played', playedMs: 100 });
    second.receive(stopFrame(11));
    second.drop(1000);
    await settle();
  });

  it('survives several drops, each with a full grace period', async () => {
    const t = setup();
    let socket = t.connect(startFrame());
    for (let n = 2; n <= 6; n++) {
      socket.drop(1012);
      await vi.advanceTimersByTimeAsync(11_000);
      socket = t.connect(resumedFrame(n));
    }
    expect(t.ended).toEqual([]);
    socket.drop(1012);
    await vi.advanceTimersByTimeAsync(12_000);
    expect(t.ended).toMatchObject([{ cause: 'lost' }]);
  });
});

describe('a call lost from this process', () => {
  it('comes back as a new call', async () => {
    const t = setup();
    t.connect(startFrame()).drop(1001);
    await vi.advanceTimersByTimeAsync(12_000);
    expect(t.registry.hasEnded(CALL_A)).toBe(false);

    const back = t.connect(resumedFrame(3)); // the second socket was on the other replica
    expect(back.closedWith).toBeUndefined();
    expect(t.orphans).toEqual([]);
    expect(t.calls).toHaveLength(2);
    expect(t.calls[1]).not.toBe(t.calls[0]);
    expect(t.registry.get(CALL_A)).toBe(t.calls[1]);
    expect(t.calls[1]?.start).toMatchObject({ resumed: true, stream_id: streamId(3) });
    expect(t.calls[0]?.start.stream_id).toBe(streamId(1));
    expect(t.calls[1]?.sendAudio(Buffer.alloc(160))).toBe('sent');

    // It is a call like any other, with an end of its own.
    back.receive(stopFrame(2));
    back.drop(1000);
    expect(t.seen).toEqual(['call', 'interrupted 1001', 'ended lost', 'call', 'ended stop']);
    expect(t.registry.hangup(CALL_A)).toBe(false);
    expect(t.ended.map((e) => e.cause)).toEqual(['lost', 'stop']);
    await settle();
  });

  it('does not come back after its callback, and does not end twice', async () => {
    const t = setup();
    t.connect(startFrame()).drop(1001);
    await vi.advanceTimersByTimeAsync(12_000);
    expect(t.registry.hangup(CALL_A, 'stream_lost')).toBe(false);
    expect(t.registry.hasEnded(CALL_A)).toBe(true);
    expect(t.connect(resumedFrame(2)).closedWith?.code).toBe(1000);
    expect(t.orphans).toMatchObject([{ endedBy: 'hangup' }]);
    expect(t.ended.map((e) => e.cause)).toEqual(['lost']);
    expect(t.calls).toHaveLength(1);
    await settle();
  });

  it('is not brought back by one of its old sockets', async () => {
    const t = setup();
    t.connect(resumedFrame(3)).drop(1001);
    await vi.advanceTimersByTimeAsync(12_000);
    for (const start of [startFrame(), startFrame({ stream_id: streamId(9), timestamp: 9000 }), resumedFrame(2), resumedFrame(3)]) {
      expect(t.connect(start).closedWith?.code).toBe(1000);
    }
    expect(t.calls).toHaveLength(1);
    expect(t.orphans).toEqual([]);
    t.connect(resumedFrame(4));
    expect(t.calls).toHaveLength(2);
    t.registry.close();
    await settle();
  });

  it('does not report its old marks again', async () => {
    const t = setup();
    const first = t.connect(startFrame());
    t.calls[0]?.sendMark('m');
    first.drop(1001);
    await vi.advanceTimersByTimeAsync(12_000);
    const back = t.connect(resumedFrame(2)); // the edge was only slow
    back.receive(markEcho(2, 'm', true, 2000));
    expect(t.seen.filter((s) => s.startsWith('mark'))).toEqual(['mark m cleared sdk']);
    t.registry.close();
    await settle();
  });
});

describe('what is kept', () => {
  it('forgets a socket that closes before its start', async () => {
    const { registry } = setup();
    const socket = new FakeSocket();
    const close = vi.spyOn(registry.accept(socket), 'close');
    socket.drop();
    registry.close(); // closes the sockets it still knows
    expect(close).not.toHaveBeenCalled();
  });

  it('does not keep the process alive, neither with a socket nor while waiting for one', () => {
    const timers = [vi.spyOn(globalThis, 'setInterval'), vi.spyOn(globalThis, 'setTimeout')];
    const running = (): boolean[] => timers.flatMap((spy) => spy.mock.results.map((r) => (r.value as NodeJS.Timeout).hasRef()));
    const t = setup();
    const socket = t.connect();
    expect(running()).toEqual([false, false]); // the pings, and the time allowed for start
    socket.receive(startFrame());
    socket.drop();
    expect(running()).toEqual([false, false, false]); // the grace period
    t.registry.close();
    for (const spy of timers) spy.mockRestore();
  });
});

describe('the end of a call', () => {
  it.each([
    // The edge took part in the close, so its 10 s window is running too.
    { code: 1000, window: undefined, grace: 12_000 },
    // It may need up to 15 s to find out before its window even starts.
    { code: 1006, window: undefined, grace: 27_000 },
    { code: 1001, window: 60_000, grace: 62_000 },
  ])('comes $grace ms after a close with $code and window $window', async ({ code, window, grace }) => {
    const t = setup(window === undefined ? {} : { reconnectWindowMs: window });
    t.connect(startFrame()).drop(code);
    await vi.advanceTimersByTimeAsync(grace - 1);
    expect(t.ended).toEqual([]);
    await vi.advanceTimersByTimeAsync(1);
    expect(t.ended).toMatchObject([{ callId: CALL_A, cause: 'lost', reason: null }]);
    expect(t.registry.hangup(CALL_A, 'stream_lost')).toBe(false);
    expect(t.ended).toHaveLength(1);
  });

  it('is told once, whichever sign comes first', async () => {
    const t = setup();
    // Callback while the socket is open.
    const socket = t.connect(startFrame());
    t.calls[0]?.sendMark('m');
    expect(t.registry.hangup(CALL_A, 'remote_hangup')).toBe(true);
    expect(t.registry.hangup(CALL_A)).toBe(false);
    socket.receive(stopFrame(2));
    await settle();
    expect(t.seen).toEqual(['call', 'mark m cleared sdk', 'ended hangup']);
    expect(socket.closedWith?.code).toBe(1000);

    // Callback while the socket is down.
    const other = { call_id: CALL_B, stream_id: streamId(50) };
    t.connect(startFrame(other)).drop();
    expect(t.registry.hangup(CALL_B, 'edge_restart')).toBe(true);
    await vi.advanceTimersByTimeAsync(60_000);
    expect(t.ended.map((e) => [e.callId, e.cause, e.reason])).toEqual([
      [CALL_A, 'hangup', 'remote_hangup'],
      [CALL_B, 'hangup', 'edge_restart'],
    ]);
  });

  it('can come from the callback before any socket', async () => {
    const t = setup();
    expect(t.registry.hangup(CALL_A, 'stream_unavailable')).toBe(true);
    expect(t.registry.hangup(CALL_A, 'stream_unavailable')).toBe(false); // a repeated delivery
    expect(t.ended).toEqual([{ callId: CALL_A, cause: 'hangup', reason: 'stream_unavailable', call: null }]);
    const late = t.connect(startFrame());
    expect(late.closedWith?.code).toBe(1000);
    expect(t.calls).toEqual([]);
    expect(t.orphans).toMatchObject([{ callId: CALL_A, endedBy: 'hangup' }]);
    await settle();
  });

  it('is final once the edge has said so: a later socket is an orphan', async () => {
    const t = setup();
    const first = t.connect(startFrame());
    first.receive(stopFrame(2));
    first.drop(1000);
    const late = t.connect(resumedFrame(2));
    late.receive(audioFrame(2));
    expect(late.closedWith?.code).toBe(1000);

    t.connect(startFrame({ call_id: CALL_B, stream_id: streamId(50) }));
    t.registry.hangup(CALL_B);
    t.connect(resumedFrame(51, { call_id: CALL_B }));
    expect(t.orphans.map((o) => [o.callId, o.endedBy])).toEqual([
      [CALL_A, 'stop'],
      [CALL_B, 'hangup'],
    ]);
    expect([CALL_A, CALL_B, 'call_unknown'].map((id) => t.registry.hasEnded(id))).toEqual([true, true, false]);
    expect(t.calls).toHaveLength(2);
    expect(t.ended).toHaveLength(2);
    await settle();
  });

  it('may be decided by a listener in the middle of a reconnect', async () => {
    const t = setup();
    t.connect(startFrame());
    t.calls[0]?.on('interrupted', () => t.registry.hangup(CALL_A));
    const second = t.connect(resumedFrame(2));
    expect(second.closedWith?.code).toBe(1000);
    expect(t.seen).toEqual(['call', 'interrupted 1006', 'ended hangup']);
    await settle();
  });

  it('does not fill the log when a listener fails on every frame', async () => {
    const log = { debug: vi.fn(), info: vi.fn(), warn: vi.fn(), error: vi.fn() };
    const t = setup({ logger: log });
    const socket = t.connect(startFrame());
    const errors = vi.fn(() => {
      throw new Error('and so does this one');
    });
    t.calls[0]?.on('audio', () => {
      throw new Error('bug');
    });
    t.calls[0]?.on('error', errors);
    for (let i = 0; i < 1000; i++) socket.receive(audioFrame(i + 2, i * 20));
    expect(errors).toHaveBeenCalledTimes(1000); // The application can still count them.
    expect(log.error.mock.calls.map(([fields]) => fields)).toEqual([
      { call_id: CALL_A, event: 'audio' },
      { call_id: CALL_A, event: 'error' },
    ]);
    t.registry.close();
    await settle();
  });

  it('is not disturbed by a logger that throws', async () => {
    const fail = (): never => {
      throw new Error('disk full');
    };
    const t = setup({ logger: { debug: fail, info: fail, warn: fail, error: fail } });
    const socket = t.connect(startFrame());
    t.connect(resumedFrame(2)).receive(stopFrame(2));
    expect(socket.closedWith?.code).toBe(1000);
    expect(t.ended).toMatchObject([{ cause: 'stop' }]);
    await settle();
  });

  it('is told to the registry although a listener of the call throws', async () => {
    const t = setup();
    const socket = t.connect(startFrame());
    const errors = vi.fn();
    t.calls[0]?.on('error', errors);
    t.calls[0]?.on('ended', () => {
      throw new Error('bug');
    });
    t.registry.on('ended', () => {
      throw new Error('bug');
    });
    socket.receive(stopFrame(2));
    expect(t.ended).toHaveLength(1);
    expect(errors).toHaveBeenCalledWith(expect.objectContaining({ code: 'listener_error' }));
    socket.drop(1000);
  });

  it('is remembered for longer than the edge repeats a callback', async () => {
    const t = setup();
    const socket = t.connect(startFrame());
    socket.receive(stopFrame(2));
    socket.drop(1000);
    await vi.advanceTimersByTimeAsync(10 * 60_000 + 30_000);
    expect(t.registry.hangup(CALL_A)).toBe(false);
    expect(t.ended).toHaveLength(1);
  });

  it('is remembered for a limited time and in limited number', async () => {
    const t = setup({ maxRemembered: 3, rememberEndedMs: 60_000 });
    for (const id of ['a', 'b', 'c', 'd']) expect(t.registry.hangup(id)).toBe(true);
    expect(t.registry.hangup('b')).toBe(false);
    expect(t.registry.hangup('a')).toBe(true); // forgotten: there was no room
    await vi.advanceTimersByTimeAsync(60_000);
    expect(t.registry.hangup('d')).toBe(true); // forgotten: too long ago
  });

  it.each([{ rememberEndedMs: 0 }, { rememberEndedMs: Number.NaN }, { maxRemembered: 0 }, { maxRemembered: -1 }])(
    'cannot be set to be forgotten at once: %o',
    (options) => {
      expect(() => new MediaCallRegistry(options)).toThrow(RangeError);
    },
  );

  it('is told once with the shortest memory, also to a listener that reports it again', () => {
    const t = setup({ maxRemembered: 1 });
    t.registry.on('ended', ({ callId }) => t.registry.hangup(callId));
    t.registry.hangup(CALL_A);
    expect(t.ended).toHaveLength(1);
  });

  it('on shutdown closes every socket so that the edge finds another replica', async () => {
    const t = setup();
    const live = t.connect(startFrame());
    const waiting = t.connect();
    t.connect(startFrame({ call_id: CALL_B, stream_id: streamId(50) })).drop();
    expect(t.registry.isClosed).toBe(false);
    t.registry.on('ended', () => expect(t.registry.isClosed).toBe(true));
    t.registry.close();
    t.registry.close();
    const late = t.connect();
    expect([live, waiting, late].map((s) => s.closedWith?.code)).toEqual([1001, 1001, 1001]);
    expect(t.ended.map((e) => e.cause)).toEqual(['shutdown', 'shutdown']);
    expect(t.registry.hasEnded(CALL_A)).toBe(false);
    await settle();
  });
});

describe('any order of events', () => {
  it('gives each call one end and at most one that is certain, no leaks and balanced marks', async () => {
    const next = random(4711);
    let cameBack = 0;
    for (let run = 0; run < 300; run++) {
      const t = setup();
      const sockets: FakeSocket[] = [];
      const echoed = new Set<unknown>();
      let streams = 0;
      let sent = 0;
      for (let step = 0; step < 25; step++) {
        const roll = next();
        const socket = sockets[Math.floor(next() * sockets.length)];
        if (roll < 0.25) sockets.push(t.connect(streams++ === 0 ? startFrame() : resumedFrame(streams)));
        else if (roll < 0.4) socket?.drop(next() < 0.5 ? 1000 : 1006);
        else if (roll < 0.6) {
          if (t.registry.get(CALL_A)?.sendMark(`m${step}`) === 'sent') sent++;
        } else if (roll < 0.75) {
          const mark = socket?.of('mark').find((m) => !echoed.has(m.name)); // the edge echoes each once
          if (mark && socket?.readyState === 1) {
            echoed.add(mark.name);
            socket.receive(markEcho(step + 2, mark.name as string));
          }
        } else if (roll < 0.77) socket?.receive(stopFrame(step + 2));
        else if (roll < 0.78) t.registry.hangup(CALL_A);
        else if (roll < 0.9) await vi.advanceTimersByTimeAsync(next() * 30_000);
        else socket?.receive(audioFrame(step + 2));
      }
      t.registry.hangup(CALL_A);
      const causes = t.ended.map((e) => e.cause);
      expect(t.ended).toHaveLength(Math.max(1, t.calls.length));
      expect(causes.slice(0, -1).every((cause) => cause === 'lost')).toBe(true); // only those come back
      cameBack += t.calls.length > 1 ? 1 : 0;
      expect(t.registry.size).toBe(0);
      expect(t.registry.hasEnded(CALL_A)).toBe(true);
      expect(t.seen.filter((s) => s.startsWith('ended'))).toHaveLength(t.calls.length);
      expect(t.seen.filter((s) => s.startsWith('mark'))).toHaveLength(sent);
      for (const life of t.seen.join('\n').split(/^call$/m)) {
        const order = life.split('\n').filter((s) => /^(interrupted|resumed)/.test(s));
        order.forEach((s, i) => expect(s).toMatch(i % 2 === 0 ? /^interrupted/ : /^resumed/));
      }
      for (const s of sockets) s.drop();
      await settle();
      expect(vi.getTimerCount()).toBe(0);
    }
    expect(cameBack).toBeGreaterThan(10); // or the test would not cover it
  });
});
