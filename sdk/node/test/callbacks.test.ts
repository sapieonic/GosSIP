import { describe, expect, it } from 'vitest';
import { CallbackFormatError, type GossipCallback, parseCallback } from '../src/index.js';
import { FakeEdge } from '../src/testing/index.js';
import { schemaProblem } from './media/schema.js';
import { clientFor, number, readApi, trunk } from './support.js';

const index = JSON.parse(readApi('fixtures/index.json')) as { fixtures: { fixture: string }[] };
const callbacks = index.fixtures.map((f) => f.fixture).filter((f) => f.startsWith('callback-'));

describe('parseCallback', () => {
  it.each(callbacks)('parses %s', (file) => {
    const text = readApi(`fixtures/${file}`);
    const parsed = parseCallback(Buffer.from(text));
    expect(parsed.event).not.toBe('unknown');
    expect(parsed).toEqual(JSON.parse(text));
  });

  it('covers every event of the contract', () => {
    const seen = new Set(callbacks.map((f) => parseCallback(readApi(`fixtures/${f}`)).event));
    const all: Record<GossipCallback['event'], true> = {
      ringing: true,
      answer: true,
      hangup: true,
      recording: true,
      'inbound-offer': true,
      'inbound-status': true,
      'edge-started': true,
    };
    expect([...seen].sort()).toEqual(Object.keys(all).sort());
  });

  it('hands an event it does not know over instead of failing', () => {
    const body = { event: 'call-transferred', event_id: 'evt_1', anything: 1 };
    expect(parseCallback(JSON.stringify(body))).toEqual({
      event: 'unknown',
      name: 'call-transferred',
      event_id: 'evt_1',
      body,
    });
    // Not fooled by names every object has.
    expect(parseCallback('{"event":"constructor"}')).toMatchObject({ event: 'unknown', event_id: undefined });
  });

  it.each([
    ['no JSON', '{"event":'],
    ['no object', '[]'],
    ['null', 'null'],
    ['no event', '{"event_id":"evt_1"}'],
    ['a known event without its fields', '{"event":"edge-started","event_id":"evt_1"}'],
  ])('throws CallbackFormatError for %s', (_name, body) => {
    expect(() => parseCallback(body)).toThrow(CallbackFormatError);
  });

  it('accepts new fields and new enum values', () => {
    const body = JSON.parse(readApi('fixtures/callback-hangup-busy.json')) as object;
    expect(parseCallback(JSON.stringify({ ...body, status: 'new-status', extra: {} }))).toMatchObject({ status: 'new-status' });
  });
});

it('FakeEdge sends callbacks that match the schemas', async () => {
  const bodies: string[] = [];
  const edge = new FakeEdge({ deliver: ({ body }) => (bodies.push(body), 204) });
  edge.setTrunk('main', trunk());
  await edge.sendEdgeStarted();
  const { call } = await clientFor(edge).calls.create({
    to: number(1),
    from: number(2),
    trunk_id: 'main',
    stream_url: 'wss://voice.example.com/media',
  });
  await edge.answer(call.id);
  await edge.end(call.id);
  const events = bodies.map((b) => parseCallback(b).event);
  expect(events).toEqual(['edge-started', 'ringing', 'answer', 'hangup']);
  for (const [i, body] of bodies.entries()) {
    expect(schemaProblem(`callback-${events[i]}.json`, JSON.parse(body))).toBeUndefined();
  }
});
