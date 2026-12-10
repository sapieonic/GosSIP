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
// # Media address policy (SSRF guard)
//
// The peer's media address comes from SDP, which an attacker can shape, and
// the RTP payload we send is audio from the consumer. A Stream therefore
// sends RTP and RTCP only to an address that Config.RemoteAllowed accepts,
// and only sources it accepts may latch; of those, only the SDP IP and
// Remote.AllowedSourceIPs (the trunk's addresses) may latch at all (ADR
// 0023). When RemoteAllowed is nil the
// default policy (DefaultRemotePolicy) allows public unicast addresses only,
// refusing loopback, private, CGNAT, link-local (cloud metadata),
// multicast, documentation and reserved addresses and the host's own
// addresses. The application MUST set Config.OwnAddrs to the edge's own
// addresses (bind, advertised/external and interface IPs). Tests and e2e
// setups that run on loopback or private networks MUST set RemoteAllowed
// explicitly (for example to allow loopback); with the default policy their
// streams send nothing. Refused SDP addresses are counted in
// Stats.RemoteRefused, refused sources in Stats.ForeignDrops.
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
	// PayloadTypeCN is the static payload type of comfort noise (RFC 3389).
	// It is never offered, but a trunk with silence suppression may send it:
	// it counts as liveness and plays out as silence.
	PayloadTypeCN uint8 = 13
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
