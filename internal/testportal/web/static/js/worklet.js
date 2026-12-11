// AudioWorklet of the test portal's browser audio (docs/test-portal-design.md §4.8).
// Loaded by audio.js with audioWorklet.addModule; registers the processor "tp-audio".
//
// Capture (input 0, the microphone): 31-tap windowed-sinc low-pass at 3.4 kHz at the
// context rate, then resampling to 8 kHz by linear interpolation; every 160 samples
// (20 ms) are packed as PCM16 little-endian (320 bytes) and posted to the main thread as
// {type: "capture", pcm: ArrayBuffer}.
//
// Playback (output 0): {type: "play", pcm: ArrayBuffer} messages of PCM16 LE at 8 kHz go
// into a 2 s ring buffer; playing starts after 60 ms of prefill and interpolates 8 kHz to
// the context rate. On underrun it plays silence, counts the underrun and waits for the
// prefill again. Latency is capped: when more than 400 ms is buffered (a burst after a
// stall), the oldest audio is dropped down to 120 ms and the trim is counted.
//
// About every 100 ms it posts {type: "levels", rx, tx, underruns, trims}: the RMS (0..1) of
// the audio played and captured, and the underrun and latency trim counts.
"use strict";

const NET_RATE = 8000;
const FRAME = 160; // samples per 20 ms frame at 8 kHz
const TAPS = 31;
const CUTOFF = 3400;
const RING = 2 * NET_RATE; // 2 s
const PREFILL = (60 * NET_RATE) / 1000; // 60 ms
const MAX_BUFFERED = (400 * NET_RATE) / 1000; // above this much buffered audio...
const TRIM_TO = (120 * NET_RATE) / 1000; // ...drop the oldest down to this

function lowPass(rate) {
  const h = new Float32Array(TAPS);
  const fc = CUTOFF / rate;
  const mid = (TAPS - 1) / 2;
  let sum = 0;
  for (let i = 0; i < TAPS; i++) {
    const n = i - mid;
    const sinc = n === 0 ? 2 * fc : Math.sin(2 * Math.PI * fc * n) / (Math.PI * n);
    const w = 0.42 - 0.5 * Math.cos((2 * Math.PI * i) / (TAPS - 1)) + 0.08 * Math.cos((4 * Math.PI * i) / (TAPS - 1));
    h[i] = sinc * w;
    sum += h[i];
  }
  for (let i = 0; i < TAPS; i++) h[i] /= sum;
  return h;
}

class TPAudio extends AudioWorkletProcessor {
  constructor() {
    super();
    // Capture.
    this.h = lowPass(sampleRate);
    this.hist = new Float32Array(TAPS); // last inputs, circular
    this.histPos = 0;
    this.step = sampleRate / NET_RATE; // input samples per 8 kHz sample
    this.pos = 0; // position of the next 8 kHz sample, in input samples from prev
    this.prev = 0; // the last filtered input sample
    this.out = new DataView(new ArrayBuffer(FRAME * 2));
    this.outN = 0;
    // Playback.
    this.ring = new Float32Array(RING);
    this.head = 0; // write index
    this.avail = 0; // samples buffered
    this.frac = 0; // fractional read position between ring[tail] and ring[tail+1]
    this.playing = false;
    this.playStep = NET_RATE / sampleRate;
    this.underruns = 0;
    this.trims = 0;
    // Levels.
    this.rxSum = 0;
    this.txSum = 0;
    this.levelN = 0;
    this.port.onmessage = (e) => {
      if (e.data && e.data.type === "play") this.enqueue(e.data.pcm);
    };
  }

  enqueue(buf) {
    const v = new DataView(buf);
    const n = Math.floor(buf.byteLength / 2);
    for (let i = 0; i < n; i++) {
      this.ring[this.head] = v.getInt16(2 * i, true) / 32768;
      this.head = (this.head + 1) % RING;
      if (this.avail < RING) this.avail++; // when full the oldest sample is overwritten
    }
    if (this.avail > MAX_BUFFERED) {
      // Keep only the newest TRIM_TO samples: the tail moves forward, the head stays.
      this.avail = TRIM_TO;
      this.frac = 0;
      this.trims++;
    }
  }

  tail() {
    return (this.head - this.avail + RING) % RING;
  }

  play(out) {
    for (let i = 0; i < out.length; i++) {
      if (!this.playing && this.avail >= PREFILL) this.playing = true;
      if (!this.playing || this.avail < 2) {
        if (this.playing) {
          this.playing = false;
          this.underruns++;
        }
        out[i] = 0;
        continue;
      }
      const t = this.tail();
      const a = this.ring[t];
      const b = this.ring[(t + 1) % RING];
      const s = a + (b - a) * this.frac;
      out[i] = s;
      this.rxSum += s * s;
      this.frac += this.playStep;
      while (this.frac >= 1 && this.avail > 0) {
        this.frac -= 1;
        this.avail--;
      }
    }
  }

  capture(input) {
    for (let i = 0; i < input.length; i++) {
      this.hist[this.histPos] = input[i];
      this.histPos = (this.histPos + 1) % TAPS;
      let y = 0;
      for (let k = 0; k < TAPS; k++) y += this.h[k] * this.hist[(this.histPos + k) % TAPS];
      // Emit every 8 kHz sample that falls between the previous and this input sample.
      while (this.pos <= 1) {
        const s = this.prev + (y - this.prev) * this.pos;
        this.txSum += s * s;
        const c = Math.max(-1, Math.min(1, s));
        this.out.setInt16(2 * this.outN, Math.round(c * 32767), true);
        this.outN++;
        if (this.outN === FRAME) {
          const pcm = this.out.buffer;
          this.port.postMessage({ type: "capture", pcm }, [pcm]);
          this.out = new DataView(new ArrayBuffer(FRAME * 2));
          this.outN = 0;
        }
        this.pos += this.step;
      }
      this.pos -= 1;
      this.prev = y;
    }
  }

  process(inputs, outputs) {
    const input = inputs[0] && inputs[0][0];
    if (input) this.capture(input);
    const out = outputs[0] && outputs[0][0];
    if (out) {
      this.play(out);
      for (let c = 1; c < outputs[0].length; c++) outputs[0][c].set(out);
      this.levelN += out.length;
    }
    if (this.levelN >= sampleRate / 10) {
      const n = this.levelN;
      this.port.postMessage({
        type: "levels",
        rx: Math.sqrt(this.rxSum / n),
        tx: Math.sqrt(this.txSum / Math.max(1, (n * NET_RATE) / sampleRate)),
        underruns: this.underruns,
        trims: this.trims,
      });
      this.rxSum = 0;
      this.txSum = 0;
      this.levelN = 0;
    }
    return true;
  }
}

registerProcessor("tp-audio", TPAudio);
