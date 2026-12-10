package media

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/sapieonic/gossip/internal/clips"
	"github.com/sapieonic/gossip/internal/rtp"
)

// WAV formats this decoder accepts besides what clips.Decode takes (§4.7).
var wavRates = []uint32{8000, 11025, 16000, 22050, 32000, 44100, 48000}

const (
	wavFormatPCM = 1
	// cutoffHz is the low-pass corner before resampling to 8 kHz (telephone band).
	cutoffHz = 3400
	// halfWidthOut is the half-width of the resampling filter in 8 kHz output periods; the
	// kernel spans 2 × 32 periods (8 ms), which puts 3.9 kHz well into the stop band.
	halfWidthOut = 32
)

// DecodeWAV decodes an uploaded clip into 20 ms A-law frames (the last padded with
// silence). It tries clips.Decode first (mono 8 kHz A-law or PCM16, as the edge's clips);
// when that refuses, it accepts PCM16 LE with 1 or 2 channels at 8000, 11025, 16000, 22050,
// 32000, 44100 or 48000 Hz, downmixes, low-passes at 3.4 kHz and resamples to 8 kHz.
// Clips longer than clips.MaxDuration are refused.
func DecodeWAV(raw []byte) ([][FrameBytes]byte, error) {
	f, _, err := decodeWAV(raw)
	return f, err
}

// decodeWAV is DecodeWAV that also says how the clip was decoded.
func decodeWAV(raw []byte) ([][FrameBytes]byte, string, error) {
	if fr, err := clips.Decode(raw); err == nil {
		out := make([][FrameBytes]byte, len(fr))
		for i := range fr {
			out[i] = fr[i]
		}
		return out, "8000 Hz mono (as the edge's clips)", nil
	}
	w, err := parseWAV(raw)
	if err != nil {
		return nil, "", err
	}
	samples := w.mono()
	if w.rate != rtp.SampleRate || w.channels != 1 {
		samples = resample(samples, int(w.rate))
	}
	if len(samples) == 0 {
		return nil, "", errors.New("no audio")
	}
	frames := make([][FrameBytes]byte, (len(samples)+FrameBytes-1)/FrameBytes)
	for i := range frames {
		for j := range frames[i] {
			k := i*FrameBytes + j
			if k < len(samples) {
				frames[i][j] = rtp.EncodeALaw(clamp16(samples[k]))
			} else {
				frames[i][j] = SilenceByte
			}
		}
	}
	chans := "mono"
	if w.channels == 2 {
		chans = "stereo, downmixed"
	}
	return frames, fmt.Sprintf("PCM16 %d Hz %s, resampled to 8000 Hz", w.rate, chans), nil
}

type wavPCM struct {
	channels int
	rate     uint32
	data     []byte // PCM16 LE, whole sample frames only
}

// parseWAV walks the RIFF chunks with bounds checks. The data chunk's size is clamped to
// the file (streaming writers leave it wrong); any other chunk that overruns the file is
// refused.
func parseWAV(raw []byte) (wavPCM, error) {
	if len(raw) < 12 || string(raw[0:4]) != "RIFF" || string(raw[8:12]) != "WAVE" {
		return wavPCM{}, errors.New("not a WAV file (no RIFF/WAVE header)")
	}
	var (
		w                  wavPCM
		format, bits       uint16
		haveFmt, haveData  bool
		channels           uint16
		blockAlign, chunks int
	)
	for p := 12; p+8 <= len(raw); {
		chunks++
		if chunks > 1000 {
			return wavPCM{}, errors.New("too many chunks")
		}
		id := string(raw[p : p+4])
		size64 := uint64(binary.LittleEndian.Uint32(raw[p+4 : p+8]))
		body := p + 8
		if size64 > uint64(len(raw)-body) {
			if id != "data" {
				return wavPCM{}, fmt.Errorf("chunk %q is larger than the file", id)
			}
			size64 = uint64(len(raw) - body)
		}
		size := int(size64) //nolint:gosec // G115: bounded by len(raw) above
		switch id {
		case "fmt ":
			if size < 16 {
				return wavPCM{}, errors.New("fmt chunk is too short")
			}
			c := raw[body : body+size]
			format = binary.LittleEndian.Uint16(c[0:2])
			channels = binary.LittleEndian.Uint16(c[2:4])
			w.rate = binary.LittleEndian.Uint32(c[4:8])
			blockAlign = int(binary.LittleEndian.Uint16(c[12:14]))
			bits = binary.LittleEndian.Uint16(c[14:16])
			haveFmt = true
		case "data":
			if !haveData {
				w.data, haveData = raw[body:body+size], true
			}
		}
		p = body + size + size%2
	}
	switch {
	case !haveFmt || !haveData:
		return wavPCM{}, errors.New("missing fmt or data chunk")
	case format != wavFormatPCM || bits != 16:
		return wavPCM{}, fmt.Errorf("unsupported encoding (format %d, %d bits): use PCM 16-bit, or 8 kHz mono A-law", format, bits)
	case channels != 1 && channels != 2:
		return wavPCM{}, fmt.Errorf("unsupported channel count %d: use mono or stereo", channels)
	case !slices.Contains(wavRates, w.rate):
		return wavPCM{}, fmt.Errorf("unsupported sample rate %d Hz: use 8000, 11025, 16000, 22050, 32000, 44100 or 48000", w.rate)
	case blockAlign != 0 && blockAlign != 2*int(channels):
		return wavPCM{}, fmt.Errorf("fmt block align %d does not match %d channels of 16 bits", blockAlign, channels)
	}
	w.channels = int(channels)
	frame := 2 * w.channels
	w.data = w.data[:len(w.data)/frame*frame]
	if time.Duration(len(w.data)/frame)*time.Second/time.Duration(w.rate) > clips.MaxDuration {
		return wavPCM{}, fmt.Errorf("longer than %s", clips.MaxDuration)
	}
	return w, nil
}

// mono returns the samples as float64, stereo averaged.
func (w wavPCM) mono() []float64 {
	n := len(w.data) / (2 * w.channels)
	out := make([]float64, n)
	for i := range out {
		var sum float64
		for c := range w.channels {
			sum += float64(int16(binary.LittleEndian.Uint16(w.data[2*(i*w.channels+c):]))) //nolint:gosec // G115: sample bits
		}
		out[i] = sum / float64(w.channels)
	}
	return out
}

// polyphase is the resampling filter of one input rate, precomputed: output sample n sits
// at input time n·m/l, so its fractional offset takes only l values (the phases), and the
// taps of each phase are computed once instead of once per output sample (an 8 MiB upload
// at 48 kHz stereo decodes in tens of milliseconds, not seconds).
type polyphase struct {
	m, l  int         // output n is at input index (n·m)/l, phase (n·m)%l
	first []int       // per phase: offset of its first tap from the integer input index
	taps  [][]float64 // per phase: the filter taps
}

// newPolyphase builds the filter of rate: a 3.4 kHz Blackman-windowed sinc low-pass of
// half-width halfWidthOut output periods, sampled at each phase's exact offsets.
func newPolyphase(rate int) *polyphase {
	g := gcd(rate, rtp.SampleRate)
	p := &polyphase{m: rate / g, l: rtp.SampleRate / g}
	ratio := float64(rate) / rtp.SampleRate
	half := halfWidthOut * ratio // in input samples
	fc := float64(cutoffHz) / float64(rate)
	p.first = make([]int, p.l)
	p.taps = make([][]float64, p.l)
	for ph := range p.l {
		frac := float64(ph) / float64(p.l)
		lo := int(math.Ceil(frac - half))
		hi := int(math.Floor(frac + half))
		p.first[ph] = lo
		taps := make([]float64, 0, hi-lo+1)
		for j := lo; j <= hi; j++ {
			d := float64(j) - frac
			taps = append(taps, 2*fc*sinc(2*fc*d)*blackman(d/half))
		}
		p.taps[ph] = taps
	}
	return p
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// resample low-passes x (sampled at rate) at 3.4 kHz and samples it at 8 kHz: each output
// sample is the filter centred on its exact input time. Near the edges, where part of the
// filter falls outside x, the taps used are renormalised.
func resample(x []float64, rate int) []float64 {
	p := newPolyphase(rate)
	nOut := len(x) * p.l / p.m
	out := make([]float64, nOut)
	for n := range out {
		i, ph := n*p.m/p.l, n*p.m%p.l
		taps := p.taps[ph]
		k0 := i + p.first[ph]
		lo, hi := max(0, -k0), min(len(taps), len(x)-k0)
		var acc, norm float64
		for j := lo; j < hi; j++ {
			acc += x[k0+j] * taps[j]
			norm += taps[j]
		}
		if norm != 0 {
			out[n] = acc / norm
		}
	}
	return out
}

func sinc(x float64) float64 {
	if x == 0 {
		return 1
	}
	return math.Sin(math.Pi*x) / (math.Pi * x)
}

// blackman is the Blackman window on u ∈ [−1, 1].
func blackman(u float64) float64 {
	if u <= -1 || u >= 1 {
		return 0
	}
	a := math.Pi * (u + 1)
	return 0.42 - 0.5*math.Cos(a) + 0.08*math.Cos(2*a)
}

func clamp16(v float64) int16 {
	switch {
	case v >= math.MaxInt16:
		return math.MaxInt16
	case v <= math.MinInt16:
		return math.MinInt16
	}
	return int16(math.Round(v))
}
