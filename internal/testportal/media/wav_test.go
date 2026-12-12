package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/rtp"
)

func TestALawRoundTripMatchesRTP(t *testing.T) {
	pcm := make([]byte, 2*65536)
	for i := range 65536 {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(i))
	}
	alaw := make([]byte, 65536)
	if n := PCM16ToALaw(alaw, pcm); n != 65536 {
		t.Fatalf("encoded %d", n)
	}
	back := make([]byte, len(pcm))
	if n := ALawToPCM16(back, alaw); n != len(pcm) {
		t.Fatalf("decoded %d bytes", n)
	}
	for i := range 65536 {
		s := int16(uint16(i))
		if alaw[i] != rtp.EncodeALaw(s) {
			t.Fatalf("sample %d: encoded %#x, rtp %#x", s, alaw[i], rtp.EncodeALaw(s))
		}
		if got := int16(binary.LittleEndian.Uint16(back[2*i:])); got != rtp.ALawSample(alaw[i]) {
			t.Fatalf("code %#x: decoded %d, rtp %d", alaw[i], got, rtp.ALawSample(alaw[i]))
		}
	}
}

func TestALawKnownPairs(t *testing.T) {
	for _, c := range []struct {
		pcm  int16
		code byte
	}{{0, 0xD5}, {-1, 0x55}, {32767, 0xAA}, {-32768, 0x2A}, {16, 0xD4}} {
		var p [2]byte
		binary.LittleEndian.PutUint16(p[:], uint16(c.pcm))
		var a [1]byte
		PCM16ToALaw(a[:], p[:])
		if a[0] != c.code {
			t.Errorf("PCM %d → %#x, want %#x", c.pcm, a[0], c.code)
		}
	}
	var out [2]byte
	ALawToPCM16(out[:], []byte{0xD5})
	if v := int16(binary.LittleEndian.Uint16(out[:])); v != 8 {
		t.Errorf("0xD5 decodes to %d, want 8", v)
	}
	// Short destinations are respected.
	if n := ALawToPCM16(make([]byte, 3), []byte{1, 2, 3}); n != 2 {
		t.Errorf("ALawToPCM16 into 3 bytes wrote %d", n)
	}
	if n := PCM16ToALaw(make([]byte, 1), make([]byte, 7)); n != 1 {
		t.Errorf("PCM16ToALaw into 1 byte wrote %d", n)
	}
}

// sine returns n samples of a sine of freq Hz at amplitude amp (0..1 of full scale).
func sine(rate, freq int, amp float64, n int) []int16 {
	out := make([]int16, n)
	for i := range out {
		out[i] = int16(amp * 32767 * math.Sin(2*math.Pi*float64(freq)*float64(i)/float64(rate)))
	}
	return out
}

// chunk is one RIFF chunk.
func chunk(id string, body []byte) []byte {
	b := append([]byte(id), 0, 0, 0, 0)
	binary.LittleEndian.PutUint32(b[4:], uint32(len(body)))
	b = append(b, body...)
	if len(body)%2 == 1 {
		b = append(b, 0)
	}
	return b
}

func riff(chunks ...[]byte) []byte {
	body := []byte("WAVE")
	for _, c := range chunks {
		body = append(body, c...)
	}
	return chunk("RIFF", body)
}

func fmtChunk(format, channels uint16, rate uint32, bits uint16) []byte {
	b := make([]byte, 16)
	binary.LittleEndian.PutUint16(b[0:], format)
	binary.LittleEndian.PutUint16(b[2:], channels)
	binary.LittleEndian.PutUint32(b[4:], rate)
	binary.LittleEndian.PutUint32(b[8:], rate*uint32(channels)*uint32(bits)/8)
	binary.LittleEndian.PutUint16(b[12:], channels*bits/8)
	binary.LittleEndian.PutUint16(b[14:], bits)
	return chunk("fmt ", b)
}

// pcmWAV builds a PCM16 WAV; samples are interleaved when channels is 2 (each sample used
// for both channels).
func pcmWAV(rate uint32, channels uint16, samples []int16) []byte {
	data := make([]byte, 0, len(samples)*2*int(channels))
	for _, s := range samples {
		for range channels {
			data = binary.LittleEndian.AppendUint16(data, uint16(s))
		}
	}
	return riff(fmtChunk(1, channels, rate, 16), chunk("data", data))
}

func rms(x []float64) float64 {
	var s float64
	for _, v := range x {
		s += v * v
	}
	return math.Sqrt(s / float64(len(x)))
}

func framesPCM(frames [][FrameBytes]byte) []float64 {
	var all [][]byte
	for i := range frames {
		all = append(all, frames[i][:])
	}
	return decodeFrames(all...)
}

func TestDecodeWAV8kViaClips(t *testing.T) {
	alaw := bytes.Repeat([]byte{0xAA, 0x2A}, 200) // 400 samples
	aWAV := riff(fmtChunk(6, 1, 8000, 8), chunk("data", alaw))
	frames, src, err := decodeWAV(aWAV)
	if err != nil || len(frames) != 3 || !strings.Contains(src, "as the edge") {
		t.Fatalf("A-law: %d frames, %q, %v", len(frames), src, err)
	}
	if frames[0][0] != 0xAA || frames[2][79] != 0x2A || frames[2][80] != SilenceByte {
		t.Fatal("A-law frames differ from the file")
	}
	frames, _, err = decodeWAV(pcmWAV(8000, 1, sine(8000, 1000, 0.3, 1600)))
	if err != nil || len(frames) != 10 {
		t.Fatalf("PCM 8 kHz: %d frames, %v", len(frames), err)
	}
}

func TestDecodeWAV48kStereoResampled(t *testing.T) {
	const secs = 1
	tone, src, err := decodeWAV(pcmWAV(48000, 2, sine(48000, 1000, 0.5, 48000*secs)))
	if err != nil {
		t.Fatal(err)
	}
	if len(tone) != 50*secs {
		t.Fatalf("%d frames, want %d", len(tone), 50*secs)
	}
	if !strings.Contains(src, "48000") || !strings.Contains(src, "stereo") {
		t.Fatalf("source %q", src)
	}
	x := framesPCM(tone)
	mid := x[800 : len(x)-800] // skip the filter's edges
	if r := rms(mid) / (0.5 * 32767 / math.Sqrt2); r < 0.85 || r > 1.1 {
		t.Fatalf("1 kHz kept at %.2f of its level", r)
	}
	if p1, p2 := goertzel(mid, 1000), goertzel(mid, 2000); p2*100 > p1 {
		t.Fatalf("1 kHz tone distorted: 2 kHz power %g vs %g", p2, p1)
	}
	high, _, err := decodeWAV(pcmWAV(48000, 2, sine(48000, 3900, 0.5, 48000*secs)))
	if err != nil {
		t.Fatal(err)
	}
	y := framesPCM(high)
	if r := rms(y[800:len(y)-800]) / rms(mid); r > 0.1 {
		t.Fatalf("3.9 kHz only attenuated to %.2f of the 1 kHz level", r)
	}
}

func TestDecodeWAVRates(t *testing.T) {
	for _, rate := range wavRates {
		frames, _, err := decodeWAV(pcmWAV(rate, 2, sine(int(rate), 1000, 0.3, int(rate)/5)))
		if err != nil {
			t.Fatalf("%d Hz: %v", rate, err)
		}
		if len(frames) != 10 {
			t.Fatalf("%d Hz: %d frames, want 10", rate, len(frames))
		}
	}
}

func TestDecodeWAVRefused(t *testing.T) {
	good := pcmWAV(16000, 1, sine(16000, 1000, 0.3, 1600))
	long := riff(fmtChunk(1, 1, 48000, 16), chunk("data", make([]byte, 2*48000*61)))
	overrun := riff(fmtChunk(1, 1, 16000, 16), chunk("LIST", []byte("abcd")), chunk("data", make([]byte, 320)))
	binary.LittleEndian.PutUint32(overrun[12+24+4:], 1<<30) // LIST claims 1 GiB
	cases := map[string][]byte{
		"empty":          nil,
		"not riff":       []byte("hello world, this is not a wav"),
		"truncated":      good[:30],
		"short fmt":      riff(chunk("fmt ", make([]byte, 10)), chunk("data", make([]byte, 320))),
		"no data":        riff(fmtChunk(1, 1, 16000, 16)),
		"oversized":      long,
		"chunk overruns": overrun,
		"8 bit":          riff(fmtChunk(1, 1, 16000, 8), chunk("data", make([]byte, 320))),
		"float":          riff(fmtChunk(3, 1, 16000, 32), chunk("data", make([]byte, 320))),
		"3 channels":     riff(fmtChunk(1, 3, 16000, 16), chunk("data", make([]byte, 312))),
		"odd rate":       riff(fmtChunk(1, 1, 12345, 16), chunk("data", make([]byte, 320))),
		"silent":         riff(fmtChunk(1, 2, 16000, 16), chunk("data", nil)),
	}
	for name, raw := range cases {
		if _, err := DecodeWAV(raw); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestDecodeWAVOddChunks(t *testing.T) {
	// An odd-sized chunk before data is padded to an even size; the data size is clamped to
	// the file when a writer left it wrong.
	data := make([]byte, 2*1600)
	raw := riff(chunk("LIST", []byte("odd")), fmtChunk(1, 1, 16000, 16), chunk("data", data))
	if frames, err := DecodeWAV(raw); err != nil || len(frames) != 5 {
		t.Fatalf("odd LIST chunk: %d frames, %v", len(frames), err)
	}
	cut := raw[:len(raw)-1000]
	if frames, err := DecodeWAV(cut); err != nil || len(frames) != 4 {
		t.Fatalf("data cut short: %d frames, %v", len(frames), err)
	}
}

func TestLibrary(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	l := NewClips(func() time.Time { return now })
	wav := pcmWAV(44100, 2, sine(44100, 1000, 0.3, 44100/2))
	info, err := l.Add("greeting", wav)
	if err != nil {
		t.Fatal(err)
	}
	if info.Frames != 25 || info.Duration != 500*time.Millisecond || info.Bytes != len(wav) || !info.AddedAt.Equal(now) ||
		!strings.Contains(info.Source, "44100") {
		t.Fatalf("info %+v", info)
	}
	if _, err := l.Add("Bad ID", wav); !errors.Is(err, ErrBadClipID) {
		t.Fatalf("bad id: %v", err)
	}
	if _, err := l.Add("junk", []byte("nope")); err == nil {
		t.Fatal("junk accepted")
	}
	for i := range MaxClips - 1 {
		if _, err := l.Add("c"+string(rune('a'+i)), wav); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := l.Add("one-more", wav); !errors.Is(err, ErrTooManyClips) {
		t.Fatalf("eleventh clip: %v", err)
	}
	if _, err := l.Add("greeting", wav); err != nil {
		t.Fatalf("replacing a clip when full: %v", err)
	}
	f, ok := l.Frames("greeting")
	if !ok || len(f) != 25 {
		t.Fatal("Frames")
	}
	f[0][0] = 0x11
	if g, _ := l.Frames("greeting"); g[0][0] == 0x11 {
		t.Fatal("Frames shares memory")
	}
	l.Delete("greeting")
	if _, ok := l.Frames("greeting"); ok || len(l.List()) != MaxClips-1 {
		t.Fatal("Delete")
	}
	if l.List()[0].ID != "ca" {
		t.Fatal("List not sorted")
	}
}

// TestLibraryOneDecodeAtATime: while one upload is being decoded, another gets
// ErrDecodeBusy at once (uploads cannot tie up every CPU); afterwards uploads work again.
func TestLibraryOneDecodeAtATime(t *testing.T) {
	l := NewClips(nil)
	wav := pcmWAV(16000, 1, sine(16000, 1000, 0.3, 1600))
	inDecode, release := make(chan struct{}), make(chan struct{})
	l.onDec = func() { close(inDecode); <-release }
	errc := make(chan error, 1)
	go func() { _, err := l.Add("first", wav); errc <- err }()
	<-inDecode
	if _, err := l.Add("second", wav); !errors.Is(err, ErrDecodeBusy) {
		t.Fatalf("concurrent decode: %v, want ErrDecodeBusy", err)
	}
	close(release)
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	l.onDec = nil
	if _, err := l.Add("second", wav); err != nil {
		t.Fatalf("after the first decode: %v", err)
	}
}

// resampleDirect is the filter of resample computed tap by tap for every output sample
// (the reference the polyphase tables must match).
func resampleDirect(x []float64, rate int) []float64 {
	ratio := float64(rate) / 8000
	nOut := int(float64(len(x)) / ratio)
	half := halfWidthOut * ratio
	fc := float64(cutoffHz) / float64(rate)
	out := make([]float64, nOut)
	for n := range out {
		t := float64(n) * ratio
		lo := max(0, int(math.Ceil(t-half)))
		hi := min(len(x)-1, int(math.Floor(t+half)))
		var acc, norm float64
		for k := lo; k <= hi; k++ {
			d := float64(k) - t
			h := 2 * fc * sinc(2*fc*d) * blackman(d/half)
			acc += x[k] * h
			norm += h
		}
		if norm != 0 {
			out[n] = acc / norm
		}
	}
	return out
}

// TestResamplePolyphaseMatchesDirect: the precomputed polyphase filter gives the same
// output as the filter evaluated tap by tap, at every rate (edges included), with at most
// 8000/gcd(rate, 8000) phases.
func TestResamplePolyphaseMatchesDirect(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for _, rate := range wavRates {
		if rate == 8000 {
			continue
		}
		x := make([]float64, int(rate)/10+7)
		for i := range x {
			x[i] = rng.Float64()*20000 - 10000
		}
		got, want := resample(x, int(rate)), resampleDirect(x, int(rate))
		if len(got) != len(want) {
			t.Fatalf("%d Hz: %d samples, want %d", rate, len(got), len(want))
		}
		for i := range got {
			if math.Abs(got[i]-want[i]) > 1e-6 {
				t.Fatalf("%d Hz: sample %d = %g, want %g", rate, i, got[i], want[i])
			}
		}
		if p := newPolyphase(int(rate)); p.l > 320 || len(p.taps) != p.l {
			t.Fatalf("%d Hz: %d phases", rate, p.l)
		}
	}
}

func TestClipIDFromName(t *testing.T) {
	for in, want := range map[string]string{
		"Hello World.wav":       "hello-world",
		`C:\clips\Beep_1.WAV`:   "beep_1",
		"../../etc/passwd":      "passwd",
		".wav":                  "wav",
		"---x.wav":              "x",
		strings.Repeat("a", 90): strings.Repeat("a", 64),
	} {
		if got := ClipIDFromName(in); got != want {
			t.Errorf("ClipIDFromName(%q) = %q, want %q", in, got, want)
		}
	}
}

func FuzzDecodeWAV(f *testing.F) {
	f.Add(pcmWAV(8000, 1, sine(8000, 1000, 0.3, 200)))
	f.Add(pcmWAV(48000, 2, sine(48000, 1000, 0.3, 960)))
	f.Add(riff(fmtChunk(6, 1, 8000, 8), chunk("data", []byte{1, 2, 3})))
	f.Add(riff(chunk("LIST", []byte("odd")), fmtChunk(1, 1, 22050, 16), chunk("data", make([]byte, 100))))
	f.Add([]byte("RIFF\x00\x00\x00\x00WAVE"))
	f.Fuzz(func(t *testing.T, raw []byte) {
		frames, err := DecodeWAV(raw)
		if err != nil {
			if frames != nil {
				t.Fatal("frames with an error")
			}
			return
		}
		if len(frames) == 0 || time.Duration(len(frames))*20*time.Millisecond > 60*time.Second+20*time.Millisecond {
			t.Fatalf("%d frames", len(frames))
		}
	})
}
