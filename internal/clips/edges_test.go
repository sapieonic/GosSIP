package clips

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDecodeChunkEdges: odd-sized chunks are padded, an extra chunk before data is
// skipped, a data size larger than the file (streaming writers) is tolerated, and a
// non-data chunk that overruns the file or a short fmt chunk is refused.
func TestDecodeChunkEdges(t *testing.T) {
	alaw := make([]byte, 160)
	good := WAV(6, 1, 8000, 8, alaw)
	le := binary.LittleEndian
	withList := append([]byte{}, good[:36]...) // RIFF header and fmt chunk
	withList = append(withList, "LIST"...)
	withList = le.AppendUint32(withList, 3)
	withList = append(withList, 'a', 'b', 'c', 0) // odd size, one pad byte
	withList = append(withList, good[36:]...)
	streaming := append([]byte{}, good...)
	le.PutUint32(streaming[40:], 0xFFFFFFFF)
	overrun := append([]byte{}, good[:36]...)
	overrun = append(overrun, "LIST"...)
	overrun = le.AppendUint32(overrun, 1000)
	shortFmt := append([]byte{}, good[:16]...)
	shortFmt = le.AppendUint32(shortFmt, 8)
	shortFmt = append(shortFmt, make([]byte, 8)...)
	for _, tc := range []struct {
		name string
		raw  []byte
		err  string
	}{
		{"odd chunk padded", withList, ""},
		{"streaming data size", streaming, ""},
		{"chunk overruns", overrun, "overruns"},
		{"short fmt", shortFmt, "short fmt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fr, err := Decode(tc.raw)
			if tc.err == "" {
				if err != nil || len(fr) != 1 {
					t.Fatalf("%d frames, %v", len(fr), err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("err %v, want %q", err, tc.err)
			}
		})
	}
}

// TestLoadEdges: a missing directory and an oversized file are refused; directories and
// files with invalid ids are ignored; a nil library knows no clip.
func TestLoadEdges(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("missing directory accepted")
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "adir.wav"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Bad Id.wav"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	lib, err := Load(dir)
	if err != nil || len(lib.IDs()) != 0 {
		t.Fatalf("ignored entries: %v %v", lib.IDs(), err)
	}
	big := filepath.Join(dir, "big.wav")
	if err := os.WriteFile(big, make([]byte, maxFileSize+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "longer than") {
		t.Errorf("oversized clip: %v", err)
	}
	var nilLib *Library
	if nilLib.ClipExists("x") || nilLib.IDs() != nil {
		t.Error("nil library")
	}
	if _, ok := nilLib.Frames("x"); ok {
		t.Error("nil library has frames")
	}
}
