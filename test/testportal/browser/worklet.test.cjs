'use strict';
// The audio worklet's playback buffer (static/js/worklet.js), run in node with the
// AudioWorkletGlobalScope stubbed: no browser and no stack needed. After a stall, a burst
// of audio must not leave the latency high for the rest of the call: above 400 ms buffered
// the oldest audio is dropped down to 120 ms, so the newest audio plays within 400 ms.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const { test } = require('node:test');

const RATE = 48000; // the context's sample rate
const NET = 8000;

function loadProcessor() {
  const src = fs.readFileSync(path.join(__dirname, '..', '..', '..', 'internal', 'testportal', 'web', 'static', 'js', 'worklet.js'), 'utf8');
  let cls;
  class AudioWorkletProcessor {
    constructor() { this.port = { posted: [], onmessage: null, postMessage(m) { this.posted.push(m); } }; }
  }
  const ctx = vm.createContext({ AudioWorkletProcessor, sampleRate: RATE, registerProcessor: (name, c) => { cls = c; }, Math, Float32Array, DataView, ArrayBuffer });
  vm.runInContext(src, ctx);
  assert.ok(cls, 'registerProcessor was called');
  return new cls();
}

// frame returns 20 ms of PCM16 LE at 8 kHz, every sample set to value.
function frame(value) {
  const b = new ArrayBuffer(320);
  const v = new DataView(b);
  for (let i = 0; i < 160; i++) v.setInt16(2 * i, value, true);
  return b;
}

function render(p, quanta) {
  const out = new Float32Array(128);
  const all = [];
  for (let q = 0; q < quanta; q++) {
    p.process([[]], [[out]]);
    all.push(...out);
  }
  return all;
}

test('a burst after a stall is trimmed to a low latency', () => {
  const p = loadProcessor();
  // Steady state: 100 ms buffered, nothing trimmed.
  for (let i = 0; i < 5; i++) p.enqueue(frame(1000));
  assert.equal(p.avail, 800);
  assert.equal(p.trims, 0);
  render(p, 10);
  // A stall, then 1 s of audio at once (old audio 1000, the newest 120 ms 2000).
  for (let i = 0; i < 44; i++) p.enqueue(frame(1000));
  for (let i = 0; i < 6; i++) p.enqueue(frame(2000));
  assert.ok(p.avail <= (400 * NET) / 1000, `buffered ${p.avail} samples, more than 400 ms`);
  assert.ok(p.trims >= 1, 'the trim is counted');
  // The newest audio plays within 400 ms (without the cap: after the whole second).
  const played = render(p, Math.ceil((0.5 * RATE) / 128));
  const want = 2000 / 32768;
  const first = played.findIndex((s) => Math.abs(s - want) < 1e-6);
  assert.ok(first >= 0 && first <= 0.4 * RATE, `the newest audio starts after ${first / RATE} s`);
  // The levels message reports the trims.
  render(p, Math.ceil(RATE / 10 / 128));
  const levels = p.port.posted.filter((m) => m.type === 'levels').pop();
  assert.ok(levels && levels.trims >= 1, `levels: ${JSON.stringify(levels)}`);
});

test('normal jitter is not trimmed', () => {
  const p = loadProcessor();
  for (let i = 0; i < 20; i++) p.enqueue(frame(1000)); // 400 ms exactly
  assert.equal(p.trims, 0);
  assert.equal(p.avail, 3200);
});
