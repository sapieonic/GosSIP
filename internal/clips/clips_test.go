package clips

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sapieonic/gossip/internal/rtp"
)

// WAV builds a WAV file; data is the raw sample bytes.
func WAV(format, channels uint16, rate uint32, bits uint16, data []byte) []byte {
	b := make([]byte, 0, 44+len(data))
	le := binary.LittleEndian
	b = append(b, "RIFF"...)
	b = le.AppendUint32(b, uint32(36+len(data)))
	b = append(b, "WAVEfmt "...)
	b = le.AppendUint32(b, 16)
	b = le.AppendUint16(b, format)
	b = le.AppendUint16(b, channels)
	b = le.AppendUint32(b, rate)
	b = le.AppendUint32(b, rate*uint32(channels)*uint32(bits/8))
	b = le.AppendUint16(b, channels*bits/8)
	b = le.AppendUint16(b, bits)
	b = append(b, "data"...)
	b = le.AppendUint32(b, uint32(len(data)))
	return append(b, data...)
}

func TestDecode(t *testing.T) {
	alaw := make([]byte, 400) // 2.5 frames
	for i := range alaw {
		alaw[i] = 0x55
	}
	pcm := make([]byte, 320)
	for i := 0; i < 160; i++ {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(int16(1000)))
	}
	tests := []struct {
		name   string
		raw    []byte
		frames int
		err    string
	}{
		{"alaw", WAV(6, 1, 8000, 8, alaw), 3, ""},
		{"pcm", WAV(1, 1, 8000, 16, pcm), 1, ""},
		{"stereo", WAV(6, 2, 8000, 8, alaw), 0, "mono"},
		{"16 kHz", WAV(1, 1, 16000, 16, pcm), 0, "8000"},
		{"ulaw", WAV(7, 1, 8000, 8, alaw), 0, "format 7"},
		{"empty", WAV(6, 1, 8000, 8, nil), 0, "no audio"},
		{"too long", WAV(6, 1, 8000, 8, make([]byte, 8000*61)), 0, "longer"},
		{"garbage", []byte("hello"), 0, "RIFF"},
		{"no data", WAV(6, 1, 8000, 8, alaw)[:36], 0, "missing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fr, err := Decode(tt.raw)
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("err %v, want %q", err, tt.err)
				}
				return
			}
			if err != nil || len(fr) != tt.frames {
				t.Fatalf("%d frames, %v", len(fr), err)
			}
		})
	}
	fr, _ := Decode(WAV(6, 1, 8000, 8, alaw))
	if fr[2][79] != 0x55 || fr[2][80] != rtp.ALawSilence {
		t.Fatal("last frame not padded with silence")
	}
	fr, _ = Decode(WAV(1, 1, 8000, 16, pcm))
	if fr[0][0] != rtp.EncodeALaw(1000) {
		t.Fatal("PCM not encoded to A-law")
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, b []byte) {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("closed.wav", WAV(6, 1, 8000, 8, make([]byte, 1600)))
	write("README.txt", []byte("x"))
	write("Bad Name.wav", []byte("ignored"))
	lib, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !lib.ClipExists("closed") || lib.ClipExists("README") || len(lib.IDs()) != 1 {
		t.Fatalf("ids %v", lib.IDs())
	}
	if f, ok := lib.Frames("closed"); !ok || len(f) != 10 {
		t.Fatalf("frames %d", len(f))
	}
	write("broken.wav", []byte("nope"))
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "broken.wav") {
		t.Fatalf("err %v", err)
	}
	empty, err := Load("")
	if err != nil || empty.ClipExists("closed") {
		t.Fatal(err)
	}
	if _, err := Load(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing dir accepted")
	}
	var nilLib *Library
	if nilLib.ClipExists("x") {
		t.Fatal("nil library has clips")
	}
}

func TestPlayer(t *testing.T) {
	frames := make([]rtp.Frame, 3)
	p := NewPlayer(frames)
	for i := range 3 {
		select {
		case <-p.Done():
			t.Fatalf("done after %d frames", i)
		default:
		}
		if _, ok := p.NextFrame(); !ok {
			t.Fatal("no frame")
		}
	}
	<-p.Done()
	if _, ok := p.NextFrame(); ok {
		t.Fatal("frame after end")
	}
	<-NewPlayer(nil).Done()
}

func FuzzDecode(f *testing.F) {
	f.Add(WAV(6, 1, 8000, 8, make([]byte, 320)))
	f.Add(WAV(1, 1, 8000, 16, make([]byte, 320)))
	f.Fuzz(func(t *testing.T, raw []byte) {
		fr, err := Decode(raw)
		if err == nil && len(fr) == 0 {
			t.Fatal("no frames without error")
		}
	})
}
