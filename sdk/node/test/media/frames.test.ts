import { readdirSync } from 'node:fs';
import { describe, expect, it } from 'vitest';
import {
  encodeClear,
  encodeMark,
  encodeMedia,
  encodedAudioSize,
  isMarkName,
  parseEdgeFrame,
  type MarkFrame,
  type MediaFrame,
} from '../../src/media/frames.js';
import { schemaProblem } from './schema.js';
import { fixture, random, readApi, startFrame } from './support.js';

interface IndexEntry {
  fixture: string;
  kind: string;
  schema: string;
  direction: string;
}
const index = (JSON.parse(readApi('fixtures/index.json')) as { fixtures: IndexEntry[] }).fixtures.filter(
  (f) => f.kind === 'ws_frame',
);
const fromEdge = index.filter((f) => f.direction === 'edge_to_consumer');
const toEdge = index.filter((f) => f.direction === 'consumer_to_edge');
const load = (e: IndexEntry): Record<string, unknown> => fixture(e.fixture.replace('.json', ''));

describe('contract fixtures', () => {
  it('lists every ws fixture there is', () => {
    const files = readdirSync(new URL('../../../../api/fixtures', import.meta.url)).filter((f) => f.startsWith('ws-'));
    expect(index.map((f) => f.fixture).sort()).toEqual(files.sort());
    expect(fromEdge.length).toBeGreaterThan(0);
    expect(toEdge.length).toBeGreaterThan(0);
  });

  it.each(fromEdge)('parses $fixture without losing anything', (entry) => {
    const wire = load(entry);
    expect(schemaProblem(entry.schema, wire)).toBeUndefined();
    const parsed = parseEdgeFrame(JSON.stringify(wire));
    expect(parsed.kind).toBe('frame');
    if (parsed.kind !== 'frame') return;
    const { audio, ...rest } = parsed.frame as MediaFrame;
    expect(audio ? { ...rest, payload: audio.toString('base64') } : rest).toEqual(wire);
  });

  it.each(toEdge)('encodes $fixture exactly', (entry) => {
    const wire = load(entry);
    const encoded =
      wire.event === 'media'
        ? encodeMedia(Buffer.from(wire.payload as string, 'base64'))
        : wire.event === 'mark'
          ? encodeMark(wire.name as string)
          : encodeClear();
    expect(JSON.parse(encoded)).toEqual(wire);
    expect(schemaProblem(entry.schema, JSON.parse(encoded))).toBeUndefined();
  });
});

describe('frames to the edge', () => {
  it('match the strict schema at every length', () => {
    for (const n of [1, 2, 3, 159, 160, 161, 15_999, 16_000]) {
      const text = encodeMedia(Buffer.alloc(n, 0x55));
      const frame = JSON.parse(text) as { payload: string };
      expect(schemaProblem('ws-media.json#/$defs/from_consumer', frame)).toBeUndefined();
      expect(Buffer.from(frame.payload, 'base64')).toHaveLength(n);
      expect(encodedAudioSize(n)).toBeGreaterThanOrEqual(text.length);
    }
    expect(() => encodeMedia(Buffer.alloc(0))).toThrow(RangeError);
    expect(() => encodeMedia(Buffer.alloc(16_001))).toThrow(RangeError);
  });

  it('encodes only the view of a typed array, not the memory behind it', () => {
    const whole = new Uint8Array([1, 2, 3, 4, 5]);
    const { payload } = JSON.parse(encodeMedia(whole.subarray(1, 3))) as { payload: string };
    expect([...Buffer.from(payload, 'base64')]).toEqual([2, 3]);
  });

  it('counts mark names in characters, as the edge does', () => {
    for (const name of ['a', 'x'.repeat(256), '😀'.repeat(256), 'उत्तर "17" \\ \n \u0000']) {
      expect(isMarkName(name)).toBe(true);
      const frame = JSON.parse(encodeMark(name)) as unknown;
      expect(frame).toEqual({ event: 'mark', name });
      expect(schemaProblem('ws-mark.json#/$defs/from_consumer', frame)).toBeUndefined();
    }
    for (const name of ['', 'x'.repeat(257), '😀'.repeat(257), '\ud800', 'a\udc00b', undefined, 7]) {
      expect(isMarkName(name)).toBe(false);
    }
    expect(() => encodeMark('')).toThrow(RangeError);
  });
});

describe('frames from the edge', () => {
  it('ignores unknown fields, and says when an event is unknown', () => {
    const parsed = parseEdgeFrame(JSON.stringify({ ...fixture('ws-dtmf'), later: { a: 1 } }));
    expect(parsed).toMatchObject({ kind: 'frame', frame: { event: 'dtmf', digit: '5' } });
    expect(parseEdgeFrame('{"event":"hold","sequence":4}')).toEqual({ kind: 'unknown', sequence: 4 });
    expect(parseEdgeFrame('{"event":"constructor","sequence":"4"}')).toEqual({ kind: 'unknown', sequence: undefined });
  });

  it('accepts stop reasons added later', () => {
    const parsed = parseEdgeFrame(JSON.stringify({ ...fixture('ws-stop'), reason: 'new_reason' }));
    expect(parsed).toMatchObject({ kind: 'frame', frame: { reason: 'new_reason' } });
  });

  it('keeps a stream parameter called __proto__ as plain data', () => {
    const text = JSON.stringify(startFrame()).replace('"campaign"', '"__proto__"');
    expect(parseEdgeFrame(text).kind).toBe('frame');
    expect(({} as { campaign?: string }).campaign).toBeUndefined();
  });

  it.each<[string, Record<string, unknown>, string]>([
    ['payload with bad characters', { ...fixture('ws-media-from-edge'), payload: `${'*'.repeat(214)}==` }, 'payload'],
    ['payload in the URL alphabet', { ...fixture('ws-media-from-edge'), payload: `${'_'.repeat(214)}==` }, 'payload'],
    ['payload that is short', { ...fixture('ws-media-from-edge'), payload: 'AAAA' }, 'payload'],
    ['payload that is not text', { ...fixture('ws-media-from-edge'), payload: [1] }, 'payload'],
    ['sequence missing', { ...fixture('ws-dtmf'), sequence: undefined }, 'sequence'],
    ['sequence as text', { ...fixture('ws-dtmf'), sequence: '4' }, 'sequence'],
    ['sequence no counter reaches', { ...fixture('ws-dtmf'), sequence: 1e308 }, 'sequence'],
    ['timestamp below zero', { ...fixture('ws-dtmf'), timestamp: -1 }, 'timestamp'],
    ['digit', { ...fixture('ws-dtmf'), digit: 'E' }, 'digit'],
    ['duration', { ...fixture('ws-dtmf'), duration_ms: 8192 }, 'duration_ms'],
    ['mark name', { ...fixture('ws-mark-from-edge'), name: '' }, 'name'],
    ['mark cleared', { ...fixture('ws-mark-from-edge'), cleared: 'no' }, 'cleared'],
    ['stop reason', { ...fixture('ws-stop'), reason: null }, 'reason'],
    ['call id', startFrame({ call_id: 'call_x' }), 'call_id'],
    ['stream id', startFrame({ stream_id: 4 }), 'stream_id'],
    ['start sequence', startFrame({ sequence: 2 }), 'sequence'],
    ['direction', startFrame({ direction: 'up' }), 'direction'],
    ['party', startFrame({ from: null }), 'from'],
    ['did', startFrame({ did: 5 }), 'did'],
    ['format', startFrame({ media_format: { encoding: 'audio/x-mulaw' } }), 'media_format'],
    ['format missing', startFrame({ media_format: null }), 'media_format'],
    ['parameters', startFrame({ stream_params: { a: 1 } }), 'stream_params'],
    ['record', startFrame({ record: 'yes' }), 'record'],
    ['resumed', startFrame({ resumed: 'yes' }), 'resumed'],
    ['resumed without the previous stream', startFrame({ resumed: true }), 'previous_stream_id'],
    ['previous stream without resumed', startFrame({ previous_stream_id: startFrame().stream_id }), 'previous_stream_id'],
  ])('refuses a frame with a bad %s, naming the field', (_name, frame, detail) => {
    expect(parseEdgeFrame(JSON.stringify(frame))).toMatchObject({ kind: 'invalid', detail, event: frame.event });
  });

  it.each(['', '{', 'null', '[]', '"start"', '1', '{}', '{"event":null}', '\u0000', '['.repeat(100_000)])(
    'refuses text that is not a frame (%#)',
    (text) => {
      expect(parseEdgeFrame(text).kind).toBe('invalid');
    },
  );
});

describe('arbitrary input', () => {
  const schemaOf: Record<string, string> = {
    start: 'ws-start.json',
    media: 'ws-media.json#/$defs/from_edge',
    dtmf: 'ws-dtmf.json',
    mark: 'ws-mark.json#/$defs/from_edge',
    stop: 'ws-stop.json',
  };
  const junk: unknown[] = [
    null, true, false, 0, 1, 2, -1, 1.5, 8191, '', 'a', '5', '#', 'start', 'media', 'x'.repeat(300), '\ud800',
    [], {}, [1], { a: 'b' }, { a: 1 }, `${'A'.repeat(214)}==`, 'call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7',
  ];

  it('never throws on mutated frames, and accepts every frame the schema accepts', () => {
    const next = random(20261230);
    const pick = <T>(a: readonly T[]): T => a[Math.floor(next() * a.length)] as T;
    let valid = 0;
    let refused = 0;
    for (let i = 0; i < 20_000; i++) {
      const frame = load(pick(fromEdge));
      for (let n = Math.floor(next() * 3); n > 0; n--) {
        const key = next() < 0.85 ? pick(Object.keys(frame)) : pick(['extra', 'resumed', 'previous_stream_id', '__proto__']);
        if (next() < 0.2) delete frame[key];
        else Object.defineProperty(frame, key, { value: pick(junk), enumerable: true, configurable: true, writable: true });
      }
      const parsed = parseEdgeFrame(JSON.stringify(frame));
      const schema = typeof frame.event === 'string' ? schemaOf[frame.event] : undefined;
      if (schema && !schemaProblem(schema, frame)) {
        valid++;
        expect(parsed.kind, JSON.stringify(frame)).toBe('frame');
      } else if (parsed.kind !== 'frame') refused++;
      if (parsed.kind === 'frame' && parsed.frame.event === 'media') expect(parsed.frame.audio).toHaveLength(160);
      if (parsed.kind === 'frame' && parsed.frame.event === 'mark') {
        expect(typeof (parsed.frame as MarkFrame).name).toBe('string');
      }
    }
    // The generator must reach both sides to prove anything.
    expect(valid).toBeGreaterThan(5_000);
    expect(refused).toBeGreaterThan(2_000);
  });

  it('never throws on damaged text or random bytes', () => {
    const next = random(7);
    const texts = fromEdge.map((e) => JSON.stringify(load(e)));
    for (let i = 0; i < 20_000; i++) {
      const bytes =
        i % 4 === 0
          ? Buffer.from(Array.from({ length: Math.floor(next() * 64) }, () => Math.floor(next() * 256)))
          : Buffer.from(texts[i % texts.length] ?? '');
      for (let n = 0; n < 3 && bytes.length > 0; n++) bytes[Math.floor(next() * bytes.length)] = Math.floor(next() * 256);
      const cut = next() < 0.3 ? bytes.subarray(0, Math.floor(next() * bytes.length)) : bytes;
      expect(['frame', 'unknown', 'invalid']).toContain(parseEdgeFrame(cut.toString('utf8')).kind);
    }
  });
});
