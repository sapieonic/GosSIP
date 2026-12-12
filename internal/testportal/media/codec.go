package media

import (
	"encoding/binary"
	"math"

	"github.com/sapieonic/gossip/internal/rtp"
)

// SilenceByte is A-law silence.
const SilenceByte = 0xD5

// ALawToPCM16 decodes A-law bytes into PCM16 little-endian samples in dst (two bytes per
// sample) with the ITU-T tables of internal/rtp. It decodes as many samples as fit in dst
// and returns the number of bytes written.
func ALawToPCM16(dst, alaw []byte) int {
	n := min(len(alaw), len(dst)/2)
	for i := range n {
		binary.LittleEndian.PutUint16(dst[2*i:], uint16(rtp.ALawSample(alaw[i]))) //nolint:gosec // G115: the two's-complement bit pattern on purpose
	}
	return 2 * n
}

// PCM16ToALaw encodes PCM16 little-endian samples (two bytes each; an odd last byte is
// ignored) into A-law bytes in dst with internal/rtp. It encodes as many samples as fit in
// dst and returns the number of bytes written.
func PCM16ToALaw(dst, pcm []byte) int {
	n := min(len(pcm)/2, len(dst))
	for i := range n {
		dst[i] = rtp.EncodeALaw(int16(binary.LittleEndian.Uint16(pcm[2*i:]))) //nolint:gosec // G115: the two's-complement bit pattern on purpose
	}
	return n
}

// ToneLevel is the peak amplitude of the test tone: −10 dBFS of a full-scale 16-bit sine.
var ToneLevel = 32767 * math.Pow(10, -10.0/20)

// toneFrame is computed once: 1 kHz at 8 kHz is 8 samples per cycle, so one 160-sample frame
// holds exactly 20 cycles and repeats without a click.
var toneFrame = func() (f [FrameBytes]byte) {
	for i := range f {
		s := ToneLevel * math.Sin(2*math.Pi*float64(i)/8+math.Pi/8)
		f[i] = rtp.EncodeALaw(int16(math.Round(s)))
	}
	return f
}()

// ToneFrame returns one 20 ms A-law frame of a 1 kHz sine at −10 dBFS.
func ToneFrame() [FrameBytes]byte { return toneFrame }
