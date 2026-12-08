package rtp

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

// The SHA-256 of the 256-entry conversion tables, indexed by input code. The
// reference is the published copy of G.711 Tables 3 and 4 (as transcribed in
// spandsp's g711.c, "copied from the CCITT G.711 specification"). The widely
// copied Sun g711.c differs in two entry pairs (μ 0x2F/0xAF and A 0x1A/0x9A);
// see TestG711ReferencePairs.
const (
	ulawToALawSHA = "021355cc78820e9e43a87564118844f4b6e443f355675db65083435a181e3f61"
	alawToULawSHA = "c1515c134eca6f1dd608e1bdf78e3e66c83d349952ab8b966ae41dad8f230c0a"
)

func TestG711TablesMatchReference(t *testing.T) {
	u2a := sha256.Sum256(ulawToALaw[:])
	if got := hex.EncodeToString(u2a[:]); got != ulawToALawSHA {
		t.Errorf("μ→A table hash %s, want %s", got, ulawToALawSHA)
	}
	a2u := sha256.Sum256(alawToULaw[:])
	if got := hex.EncodeToString(a2u[:]); got != alawToULawSHA {
		t.Errorf("A→μ table hash %s, want %s", got, alawToULawSHA)
	}
}

func TestG711ReferencePairs(t *testing.T) {
	u2a := []struct{ u, a byte }{
		{0xFF, 0xD5}, // +0 → A-law silence
		{0x7F, 0x55}, // -0
		{0x80, 0xAA}, // +max
		{0x00, 0x2A}, // -max
		{0x10, 0x3A},
		{0x45, 0x6D},
		{0xC3, 0xEF},
		{0x2F, 0x1A}, // Table 3 entry the Sun copy gets wrong (0x05)
		{0xAF, 0x9A},
		{0xF0, 0xD5 ^ 0x07}, // μ magnitude 15 → A magnitude 7
	}
	for _, tc := range u2a {
		var out [1]byte
		ULawToALaw(out[:], []byte{tc.u})
		if out[0] != tc.a {
			t.Errorf("μ %#02x → A %#02x, want %#02x", tc.u, out[0], tc.a)
		}
	}
	a2u := []struct{ a, u byte }{
		{0xD5, 0xFE}, // A-law has no zero: +8 maps to μ +8
		{0x55, 0x7E},
		{0xAA, 0x80},
		{0x2A, 0x00},
		{0x40, 0x62},
		{0x77, 0x59},
		{0xE1, 0xC9},
		{0x1A, 0x2F}, // Table 4 entry the Sun copy gets wrong (0x30)
		{0x9A, 0xAF},
	}
	for _, tc := range a2u {
		var out [1]byte
		ALawToULaw(out[:], []byte{tc.a})
		if out[0] != tc.u {
			t.Errorf("A %#02x → μ %#02x, want %#02x", tc.a, out[0], tc.u)
		}
	}
}

func TestG711ConversionProperties(t *testing.T) {
	for c := range 256 {
		b := byte(c)
		// Sign is preserved.
		if (ulawToALaw[b]&0x80 != 0) != (b&0x80 != 0) {
			t.Errorf("μ %#02x changes sign", b)
		}
		if (alawToULaw[b]&0x80 != 0) != (b&0x80 != 0) {
			t.Errorf("A %#02x changes sign", b)
		}
		// Converted codes stay close to the original level (within one
		// A-law step, which is at most 1024 at the top segment).
		if d := abs(int(ALawSample(ulawToALaw[b])) - int(ULawSample(b))); d > 1024 {
			t.Errorf("μ %#02x → A level differs by %d", b, d)
		}
		if d := abs(int(ULawSample(alawToULaw[b])) - int(ALawSample(b))); d > 1024 {
			t.Errorf("A %#02x → μ level differs by %d", b, d)
		}
	}
	// Monotonic in magnitude.
	for i := 1; i < 128; i++ {
		if ulawMagToALawMag[i] < ulawMagToALawMag[i-1] || alawMagToULawMag[i] < alawMagToULawMag[i-1] {
			t.Fatalf("magnitude table not monotonic at %d", i)
		}
	}
	// In place conversion works.
	buf := []byte{0xFF, 0x80, 0x00}
	if n := ULawToALaw(buf, buf); n != 3 || buf[0] != 0xD5 || buf[1] != 0xAA || buf[2] != 0x2A {
		t.Fatalf("in place: %x", buf)
	}
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func TestG711Decode(t *testing.T) {
	tests := []struct {
		name string
		got  int16
		want int16
	}{
		{"A 0xD5", ALawSample(0xD5), 8},
		{"A 0x55", ALawSample(0x55), -8},
		{"A 0xAA", ALawSample(0xAA), 32256},
		{"A 0x2A", ALawSample(0x2A), -32256},
		{"A 0x80", ALawSample(0x80), 5504},
		{"A 0xC5", ALawSample(0xC5), 264},
		{"μ 0xFF", ULawSample(0xFF), 0},
		{"μ 0x7F", ULawSample(0x7F), 0},
		{"μ 0x80", ULawSample(0x80), 32124},
		{"μ 0x00", ULawSample(0x00), -32124},
		{"μ 0xFE", ULawSample(0xFE), 8},
		{"μ 0xEF", ULawSample(0xEF), 132},
	}
	for _, tc := range tests {
		if tc.got != tc.want {
			t.Errorf("%s = %d, want %d", tc.name, tc.got, tc.want)
		}
	}
	src := []byte{0xD5, 0xAA}
	dst := make([]int16, 2)
	if n := ALawToPCM(dst, src); n != 2 || dst[0] != 8 || dst[1] != 32256 {
		t.Fatalf("ALawToPCM %v", dst)
	}
	if n := ULawToPCM(dst, []byte{0x80}); n != 1 || dst[0] != 32124 {
		t.Fatalf("ULawToPCM %v", dst)
	}
}

func TestG711EncodeRoundTrip(t *testing.T) {
	for c := range 256 {
		b := byte(c)
		if got := EncodeALaw(ALawSample(b)); got != b {
			t.Errorf("A %#02x: encode(decode) = %#02x", b, got)
		}
		want := b
		if b == 0x7F { // -0 encodes as +0
			want = 0xFF
		}
		if got := EncodeULaw(ULawSample(b)); got != want {
			t.Errorf("μ %#02x: encode(decode) = %#02x", b, got)
		}
	}
	// Extremes clip.
	for _, tc := range []struct {
		in   int16
		a, u byte
	}{{32767, 0xAA, 0x80}, {-32768, 0x2A, 0x00}, {0, 0xD5, 0xFF}} {
		if a := EncodeALaw(tc.in); a != tc.a {
			t.Errorf("EncodeALaw(%d) = %#02x, want %#02x", tc.in, a, tc.a)
		}
		if u := EncodeULaw(tc.in); u != tc.u {
			t.Errorf("EncodeULaw(%d) = %#02x, want %#02x", tc.in, u, tc.u)
		}
	}
}

func BenchmarkULawToALaw(b *testing.B) {
	src := make([]byte, FrameSamples)
	dst := make([]byte, FrameSamples)
	b.ReportAllocs()
	for b.Loop() {
		ULawToALaw(dst, src)
	}
}
