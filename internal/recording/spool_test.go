package recording

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/rtp"
)

// crashRecording records n slots and "crashes": the file is closed without Close, so
// the header still says zero data and buffered audio is lost.
func crashRecording(t *testing.T, dir string, clk *fakeClock, callID string, n int) {
	t.Helper()
	crashRecordingIn(t, newTestSpool(t, dir, clk), clk, callID, n)
}

func crashRecordingIn(t *testing.T, s *Spool, clk *fakeClock, callID string, n int) {
	t.Helper()
	r, err := s.Start(testMeta(callID))
	if err != nil {
		t.Fatal(err)
	}
	start := clk.Now()
	for i := range n {
		clk.Set(start.Add(time.Duration(i) * rtp.FrameDuration))
		r.Trunk(patternFrame(i))
		r.Consumer(patternFrame(i + 1000))
	}
	waitWritten(t, r, int64(2*n))
	r.mu.Lock()
	_ = r.f.Close()
	r.err = os.ErrClosed // the writer stops; the process is "dead"
	r.mu.Unlock()
}

func writeFile(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestScanRepairsUnclosedRecording(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock()
	crashRecording(t, dir, clk, testCallA, 150) // 3 s: at least two buffer flushes
	tmp := filepath.Join(dir, testCallA+".wav.tmp")
	// A torn last write: three stray bytes after the last whole sample frame.
	f, err := os.OpenFile(tmp, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte{1, 2, 3})
	_ = f.Close()

	clk.Advance(time.Hour)
	s := newTestSpool(t, dir, clk) // a new process
	items, err := s.Scan()
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %d", len(items))
	}
	it := items[0]
	if !it.Repaired || it.State != StateClosed || it.SizeBytes <= HeaderSize || exists(tmp) {
		t.Fatalf("item = %+v, tmp exists %v", it, exists(tmp))
	}
	w := parseFile(t, filepath.Join(dir, testCallA+".wav"))
	slots := len(w.Trunk) / rtp.FrameSamples // whole slots; the tail may be partial
	if slots == 0 || int64(len(w.Trunk))*1000/SampleRate != it.DurationMS {
		t.Errorf("samples %d, duration %d ms", len(w.Trunk), it.DurationMS)
	}
	for i := range slots {
		if !slices.Equal(frameAt(w.Trunk, i), decoded(patternFrame(i))) {
			t.Fatalf("trunk slot %d differs after repair", i)
		}
	}
	if !it.EndedAt.Equal(it.StartedAt.Add(time.Duration(it.DurationMS) * time.Millisecond)) {
		t.Errorf("ended_at %v", it.EndedAt)
	}
	if sum, _, _ := hashFile(filepath.Join(dir, testCallA+".wav")); sum != it.SHA256 {
		t.Error("sha256 does not match the repaired file")
	}
	if disk := readMeta(t, dir, testCallA); disk.SHA256 != it.SHA256 || !disk.Repaired {
		t.Errorf("metadata not updated: %+v", disk)
	}
	// A second scan finds the same item, unchanged.
	again, err := s.Scan()
	if err != nil || len(again) != 1 || again[0].SHA256 != it.SHA256 {
		t.Errorf("rescan = %+v, %v", again, err)
	}
}

func TestScanCrashCases(t *testing.T) {
	type setup func(t *testing.T, dir string, clk *fakeClock)
	tests := []struct {
		name      string
		setup     setup
		wantItems []string
		present   []string // files expected afterwards
		absent    []string
	}{
		{
			name: "audio temp shorter than a header",
			setup: func(t *testing.T, dir string, clk *fakeClock) {
				crashRecording(t, dir, clk, testCallA, 0)
				writeFile(t, filepath.Join(dir, testCallA+".wav.tmp"), []byte("RIFF\x00"))
			},
			wantItems: []string{testCallA},
			present:   []string{testCallA + ".wav", testCallA + ".json"},
			absent:    []string{testCallA + ".wav.tmp"},
		},
		{
			// D1: the recording is lost; the item comes back failed (audio_lost) so the
			// failed recording callback goes out.
			name: "metadata without audio is given up",
			setup: func(t *testing.T, dir string, clk *fakeClock) {
				recordCall(t, newTestSpool(t, dir, clk), clk, testMeta(testCallA), 5)
				_ = os.Remove(filepath.Join(dir, testCallA+".wav"))
			},
			wantItems: []string{testCallA},
			present:   []string{testCallA + ".json"},
		},
		{
			name: "failed item whose audio move was cut short",
			setup: func(t *testing.T, dir string, clk *fakeClock) {
				s := newTestSpool(t, dir, clk)
				it := recordCall(t, s, clk, testMeta(testCallA), 5)
				it.State, it.FailureReason, it.FailedAt = StateFailed, callbacks.RecordingUploadGaveUp, clk.Now()
				if err := s.save(it); err != nil {
					t.Fatal(err)
				}
			},
			wantItems: []string{testCallA},
			present:   []string{testCallA + ".json", "failed/" + testCallA + ".wav"},
			absent:    []string{testCallA + ".wav"},
		},
		{
			name: "audio without metadata is left alone",
			setup: func(t *testing.T, dir string, clk *fakeClock) {
				recordCall(t, newTestSpool(t, dir, clk), clk, testMeta(testCallA), 5)
				_ = os.Remove(filepath.Join(dir, testCallA+".json"))
			},
			present: []string{testCallA + ".wav"},
		},
		{
			name: "audio temp without metadata is removed",
			setup: func(t *testing.T, dir string, clk *fakeClock) {
				writeFile(t, filepath.Join(dir, testCallA+".wav.tmp"), bytes.Repeat([]byte{1}, 100))
			},
			absent: []string{testCallA + ".wav.tmp"},
		},
		{
			name: "half-written metadata temp is removed, the old metadata wins",
			setup: func(t *testing.T, dir string, clk *fakeClock) {
				recordCall(t, newTestSpool(t, dir, clk), clk, testMeta(testCallA), 5)
				writeFile(t, filepath.Join(dir, testCallA+".json.tmp"), []byte(`{"version":1,"sta`))
			},
			wantItems: []string{testCallA},
			absent:    []string{testCallA + ".json.tmp"},
		},
		{
			name: "corrupt metadata goes to failed/",
			setup: func(t *testing.T, dir string, clk *fakeClock) {
				recordCall(t, newTestSpool(t, dir, clk), clk, testMeta(testCallA), 5)
				writeFile(t, filepath.Join(dir, testCallA+".json"), []byte(`{"version":1,"sta`))
			},
			present: []string{"failed/" + testCallA + ".json", "failed/" + testCallA + ".wav"},
			absent:  []string{testCallA + ".json", testCallA + ".wav"},
		},
		{
			name: "crash between rename and metadata update",
			setup: func(t *testing.T, dir string, clk *fakeClock) {
				s := newTestSpool(t, dir, clk)
				it := recordCall(t, s, clk, testMeta(testCallA), 5)
				it.State, it.SHA256, it.SizeBytes, it.EndedAt = StateRecording, "", 0, time.Time{}
				if err := s.save(it); err != nil {
					t.Fatal(err)
				}
			},
			wantItems: []string{testCallA},
		},
		{
			name: "stale audio temp next to a finished file",
			setup: func(t *testing.T, dir string, clk *fakeClock) {
				recordCall(t, newTestSpool(t, dir, clk), clk, testMeta(testCallA), 5)
				writeFile(t, filepath.Join(dir, testCallA+".wav.tmp"), []byte("junk"))
			},
			wantItems: []string{testCallA},
			absent:    []string{testCallA + ".wav.tmp"},
		},
		{
			name: "unrelated files are ignored",
			setup: func(t *testing.T, dir string, _ *fakeClock) {
				writeFile(t, filepath.Join(dir, "README"), []byte("x"))
				writeFile(t, filepath.Join(dir, "notacall.json"), []byte("{}"))
			},
			present: []string{"README", "notacall.json"},
		},
		{
			name: "several items come back oldest first",
			setup: func(t *testing.T, dir string, clk *fakeClock) {
				s := newTestSpool(t, dir, clk)
				recordCall(t, s, clk, testMeta(testCallC), 2)
				recordCall(t, s, clk, testMeta(testCallA), 2)
				crashRecording(t, dir, clk, testCallB, 2)
			},
			wantItems: []string{testCallC, testCallA, testCallB},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			clk := newFakeClock()
			tc.setup(t, dir, clk)
			items, err := newTestSpool(t, dir, clk).Scan()
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, it := range items {
				ids = append(ids, it.CallID)
				if it.State == StateFailed {
					if it.FailureReason == "" || it.FailedAt.IsZero() || readMeta(t, dir, it.CallID).State != StateFailed {
						t.Errorf("%s: failed item %+v", it.CallID, it)
					}
					continue
				}
				w := parseFile(t, filepath.Join(dir, it.CallID+".wav"))
				if int64(len(w.Trunk))*BlockAlign+HeaderSize != it.SizeBytes || it.SHA256 == "" {
					t.Errorf("%s: inconsistent item %+v", it.CallID, it)
				}
			}
			if !slices.Equal(ids, tc.wantItems) {
				t.Errorf("items = %v, want %v", ids, tc.wantItems)
			}
			for _, p := range tc.present {
				if !exists(filepath.Join(dir, p)) {
					t.Errorf("%s missing", p)
				}
			}
			for _, p := range tc.absent {
				if exists(filepath.Join(dir, p)) {
					t.Errorf("%s still present", p)
				}
			}
		})
	}
}

func TestScanSkipsActiveRecordings(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock()
	s := newTestSpool(t, dir, clk)
	r, err := s.Start(testMeta(testCallA))
	if err != nil {
		t.Fatal(err)
	}
	items, err := s.Scan()
	if err != nil || len(items) != 0 {
		t.Fatalf("scan = %v, %v", items, err)
	}
	if !exists(filepath.Join(dir, testCallA+".wav.tmp")) {
		t.Fatal("scan touched an open recording")
	}
	closeAndWait(t, r)
}

// FuzzRepairWAV checks that any audio temp file is repaired into a valid WAV.
func FuzzRepairWAV(f *testing.F) {
	h := wavHeader(0)
	f.Add(h[:])
	f.Add([]byte{})
	f.Add(append(h[:], 1, 2, 3, 4, 5))
	dir := f.TempDir()
	f.Fuzz(func(t *testing.T, data []byte) {
		path := filepath.Join(dir, "x.wav.tmp")
		writeFile(t, path, data)
		n, err := finalizeWAV(path, -1)
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		w, err := ParseWAV(bytes.NewReader(b))
		if err != nil {
			t.Fatalf("repaired file does not parse: %v", err)
		}
		var orig []byte
		if n > 0 {
			orig = data[HeaderSize : HeaderSize+n]
		}
		if int64(len(w.Trunk))*BlockAlign != n || !bytes.Equal(b[HeaderSize:], orig) {
			t.Fatal("repaired data differs from the original")
		}
	})
}

func TestParseWAVRejects(t *testing.T) {
	h := wavHeader(8)
	good := append(h[:], make([]byte, 8)...)
	tests := map[string][]byte{
		"short":      good[:10],
		"not riff":   append([]byte("RIFX"), good[4:]...),
		"truncated":  good[:HeaderSize+4],
		"mono":       func() []byte { b := bytes.Clone(good); b[22] = 1; return b }(),
		"bad length": func() []byte { b := bytes.Clone(good); b[4]++; return b }(),
	}
	for name, b := range tests {
		if _, err := ParseWAV(bytes.NewReader(b)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := ParseWAV(bytes.NewReader(good)); err != nil {
		t.Errorf("good: %v", err)
	}
}
