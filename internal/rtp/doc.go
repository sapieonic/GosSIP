// Package rtp carries G.711 audio between a trunk and GosSIP.
//
// It provides the media primitives the call layer builds on:
//
//   - G.711 tables: μ-law↔A-law (ITU-T G.711 Tables 3 and 4) and decoding to
//     linear PCM for the recorder.
//   - PortPool: shuffled even/odd RTP/RTCP port pairs, released to the tail
//     (prior-art PA-5).
//   - Stream: one UDP RTP/RTCP socket pair per call with strict symmetric
//     latching (PA-4), an adaptive 40–60 ms jitter buffer towards the
//     consumer (PA-6), a drift-free 20 ms paced sender towards the trunk,
//     RFC 4733 telephone-event reception (PA-7) and basic RTCP.
//
// Internally all audio is A-law, 8 kHz, in 20 ms frames of 160 bytes; PCMU
// trunks are converted at the edge of the Stream. The jitter buffer,
// latching, DTMF and pacing logic are plain structs driven by explicit time
// so they can be tested with a fake clock.
package rtp

import "time"

// Audio framing constants.
const (
	// SampleRate is the G.711 clock rate.
	SampleRate = 8000
	// FrameSamples is the number of samples (and A-law bytes) in one frame.
	FrameSamples = 160
	// FrameDuration is the duration of one frame.
	FrameDuration = 20 * time.Millisecond
	// ALawSilence is the A-law code for zero.
	ALawSilence byte = 0xD5
	// ULawSilence is the μ-law code for zero.
	ULawSilence byte = 0xFF
)

// Frame is 20 ms of A-law audio. It is a value type: passing it on a
// channel copies 160 bytes and allocates nothing.
type Frame [FrameSamples]byte

// SilenceFrame returns a frame of A-law silence.
func SilenceFrame() Frame {
	var f Frame
	f.Silence()
	return f
}

// Silence overwrites f with A-law silence.
func (f *Frame) Silence() {
	for i := range f {
		f[i] = ALawSilence
	}
}
