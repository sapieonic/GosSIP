import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { MediaCallRegistry, type MediaSocket } from '../../src/media/index.js';
import { FakeMedia } from '../../src/testing/media.js';
import { schemaProblem } from './schema.js';

beforeEach(() => void vi.useFakeTimers());
afterEach(() => {
  expect(vi.getTimerCount()).toBe(0);
  vi.useRealTimers();
});

function open() {
  const media = new MediaCallRegistry();
  const seen: string[] = [];
  const audio: Buffer[] = [];
  media.on('call', (call) => {
    seen.push('call');
    call.on('audio', (e) => audio.push(e.audio));
    call.on('dtmf', (e) => seen.push(`dtmf ${e.digit} at ${e.timestamp}`));
    call.on('mark', (e) => seen.push(`mark ${e.name} ${e.cleared} ${e.source}`));
    call.on('interrupted', () => seen.push('interrupted'));
    call.on('resumed', () => seen.push('resumed'));
    call.on('ended', (e) => seen.push(`ended ${e.cause} ${e.reason}`));
  });
  media.on('error', (e) => seen.push(`error ${e.code}`));
  const edge = new FakeMedia({ stream_params: { flow: 'survey' } });
  edge.connect(media);
  return { media, call: media.get(edge.callId)!, edge, seen, audio };
}

describe('FakeMedia', () => {
  it('sends only frames of the contract', () => {
    const raw: Array<Record<string, unknown>> = [];
    const edge = new FakeMedia();
    const accept = (socket: MediaSocket) =>
      socket.on('message', (data) => raw.push(JSON.parse(String(data)) as Record<string, unknown>));
    edge.connect({ accept });
    edge.speak(Buffer.alloc(200));
    edge.press('#');
    edge.connect({ accept });
    edge.hangup();
    const at = (event: string) => ({ media: 'ws-media.json#/$defs/from_edge' })[event] ?? `ws-${event}.json`;
    expect(raw.map((f) => f.event)).toEqual(['start', 'media', 'media', 'dtmf', 'start', 'stop']);
    for (const frame of raw) expect(schemaProblem(at(frame.event as string), frame)).toBeUndefined();
  });

  it('carries a call both ways, over a drop, to its end', async () => {
    const { media, call, edge, seen, audio } = open();
    expect(call.start.stream_params).toEqual({ flow: 'survey' });
    edge.speak(Buffer.alloc(240, 0x11));
    expect(audio).toEqual([Buffer.alloc(160, 0x11), Buffer.concat([Buffer.alloc(80, 0x11), Buffer.alloc(80, 0xd5)])]);
    edge.hold(5_000);
    edge.press('5');

    call.sendAudio(Buffer.alloc(8_000, 0x22));
    call.sendMark('one second');
    await vi.advanceTimersByTimeAsync(990);
    expect(seen.at(-1)).toBe('dtmf 5 at 5040');
    await vi.advanceTimersByTimeAsync(20);
    call.sendAudio(Buffer.alloc(8_000, 0x33));
    call.sendMark('barge-in');
    call.clear();
    await vi.advanceTimersByTimeAsync(0);
    call.sendAudio(Buffer.alloc(8_000, 0x44));
    call.sendMark('unplayed');
    edge.drop();
    expect(edge.isConnected).toBe(false);
    edge.connect(media);
    edge.hangup('remote_hangup');
    await vi.advanceTimersByTimeAsync(0);
    expect(seen).toEqual([
      'call',
      'dtmf 5 at 5040',
      'mark one second false edge',
      'mark barge-in true edge',
      'mark unplayed true sdk',
      'interrupted',
      'resumed',
      'ended stop remote_hangup',
    ]);
    expect(edge.heard).toEqual(
      Buffer.concat([Buffer.alloc(8_000, 0x22), Buffer.alloc(8_000, 0x33), Buffer.alloc(8_000, 0x44)]),
    );
  });

  it('plays a clip in real time, and keeps a quiet call alive', async () => {
    const { call, edge, seen } = open();
    const { done } = call.playClip(Buffer.alloc(24_000));
    await vi.advanceTimersByTimeAsync(2_900);
    expect(call.queuedMs).toBeGreaterThan(0);
    await vi.advanceTimersByTimeAsync(200);
    expect(await done).toEqual({ outcome: 'played', playedMs: 3_000 });
    await vi.advanceTimersByTimeAsync(60_000);
    expect(seen).toEqual(['call']);
    edge.hangup();
    await vi.advanceTimersByTimeAsync(0);
    expect(() => edge.speak(Buffer.alloc(160))).toThrow('no socket');
  });
});
