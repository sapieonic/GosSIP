package recording

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/rtp"
)

func TestRecorderWAVRoundTrip(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock()
	s := newTestSpool(t, dir, clk)
	it := recordCall(t, s, clk, testMeta(testCallA), 50)

	if it.State != StateClosed || it.DurationMS != 1000 || it.SizeBytes != HeaderSize+50*slotBytes {
		t.Fatalf("item = %+v", it)
	}
	if want := "gossip/2026/12/08/" + testCallA + ".wav"; it.Key != want {
		t.Errorf("key = %q, want %q", it.Key, want)
	}
	if !it.StartedAt.Equal(testEpoch) || !it.EndedAt.Equal(testEpoch.Add(time.Second)) {
		t.Errorf("times = %v .. %v", it.StartedAt, it.EndedAt)
	}
	if exists(filepath.Join(dir, testCallA+".wav.tmp")) {
		t.Error("temp audio file left behind")
	}
	path := filepath.Join(dir, testCallA+".wav")
	sum, size, err := hashFile(path)
	if err != nil || sum != it.SHA256 || size != it.SizeBytes {
		t.Errorf("hash %s size %d err %v; item %s %d", sum, size, err, it.SHA256, it.SizeBytes)
	}
	if got := readMeta(t, dir, testCallA); got.SHA256 != it.SHA256 || got.State != StateClosed || got.NextSequence != 3 {
		t.Errorf("metadata on disk = %+v", got)
	}

	w := parseFile(t, path)
	if w.SampleRate != 8000 || w.Channels != 2 || len(w.Trunk) != 50*rtp.FrameSamples {
		t.Fatalf("wav = %d Hz, %d ch, %d samples", w.SampleRate, w.Channels, len(w.Trunk))
	}
	for i := range 50 {
		seg := func(ch []int16) []int16 { return ch[i*rtp.FrameSamples : (i+1)*rtp.FrameSamples] }
		if !slices.Equal(seg(w.Trunk), decoded(patternFrame(i))) {
			t.Fatalf("trunk frame %d differs", i)
		}
		if !slices.Equal(seg(w.Consumer), decoded(patternFrame(i+1000))) {
			t.Fatalf("consumer frame %d differs", i)
		}
	}
}

// feed delivers frames to the recorder according to a schedule of slot times.
type feedStep struct {
	at    time.Duration
	side  int
	frame int // pattern seed
}

func runSchedule(t *testing.T, steps []feedStep, closeAt time.Duration) (WAV, RecorderStats) {
	t.Helper()
	dir := t.TempDir()
	clk := newFakeClock()
	s := newTestSpool(t, dir, clk)
	r, err := s.Start(testMeta(testCallA))
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range steps {
		clk.Set(testEpoch.Add(st.at))
		if st.side == sideTrunk {
			r.Trunk(patternFrame(st.frame))
		} else {
			r.Consumer(patternFrame(st.frame))
		}
	}
	clk.Set(testEpoch.Add(closeAt))
	stats := r.Stats()
	if _, err := r.Close(); err != nil {
		t.Fatal(err)
	}
	return parseFile(t, filepath.Join(dir, testCallA+".wav")), stats
}

func frameAt(ch []int16, slot int) []int16 {
	return ch[slot*rtp.FrameSamples : (slot+1)*rtp.FrameSamples]
}

func isSilent(ch []int16, from, to int) bool {
	for slot := from; slot < to; slot++ {
		for _, v := range frameAt(ch, slot) {
			if v != 0 {
				return false
			}
		}
	}
	return true
}

func TestRecorderAlignment(t *testing.T) {
	const ms = time.Millisecond
	tests := []struct {
		name    string
		steps   func() []feedStep
		closeAt time.Duration
		slots   int
		check   func(t *testing.T, w WAV, st RecorderStats)
	}{
		{
			name: "consumer silent: channel 1 is silence, trunk aligned",
			steps: func() (s []feedStep) {
				for i := range 40 {
					s = append(s, feedStep{time.Duration(i) * 20 * ms, sideTrunk, i})
				}
				return s
			},
			closeAt: 800 * ms, slots: 40,
			check: func(t *testing.T, w WAV, st RecorderStats) {
				for i := range 40 {
					if !slices.Equal(frameAt(w.Trunk, i), decoded(patternFrame(i))) {
						t.Fatalf("trunk slot %d differs", i)
					}
				}
				if !isSilent(w.Consumer, 0, 40) || st.Padded[sideConsumer] < 40-AlignSlack-1 {
					t.Errorf("consumer not silent or not padded: %+v", st)
				}
			},
		},
		{
			name: "trunk gap filled with silence",
			steps: func() (s []feedStep) {
				for i := range 50 {
					at := time.Duration(i) * 20 * ms
					if i < 10 || i >= 30 {
						s = append(s, feedStep{at, sideTrunk, i})
					}
					s = append(s, feedStep{at + ms, sideConsumer, 1000 + i})
				}
				return s
			},
			closeAt: 1000 * ms, slots: 50,
			check: func(t *testing.T, w WAV, _ RecorderStats) {
				for i := range 50 {
					if !slices.Equal(frameAt(w.Consumer, i), decoded(patternFrame(1000+i))) {
						t.Fatalf("consumer slot %d differs", i)
					}
					if (i < 10 || i >= 30) && !slices.Equal(frameAt(w.Trunk, i), decoded(patternFrame(i))) {
						t.Fatalf("trunk slot %d differs", i)
					}
				}
				if !isSilent(w.Trunk, 10, 30) {
					t.Error("trunk gap is not silent")
				}
			},
		},
		{
			name: "bursty consumer within slack stays aligned",
			steps: func() (s []feedStep) {
				for i := range 40 {
					s = append(s, feedStep{time.Duration(i) * 20 * ms, sideTrunk, i})
					if i%2 == 1 { // two consumer frames every 40 ms
						s = append(s, feedStep{time.Duration(i)*20*ms + 5*ms, sideConsumer, 999 + i},
							feedStep{time.Duration(i)*20*ms + 5*ms, sideConsumer, 1000 + i})
					}
				}
				return s
			},
			closeAt: 800 * ms, slots: 40,
			check: func(t *testing.T, w WAV, st RecorderStats) {
				for i := range 40 {
					if !slices.Equal(frameAt(w.Consumer, i), decoded(patternFrame(1000+i))) {
						t.Fatalf("consumer slot %d differs", i)
					}
				}
				if st.Padded != [2]int64{} || st.Dropped != [2]int64{} {
					t.Errorf("stats = %+v", st)
				}
			},
		},
		{
			name: "close pads both sides to the elapsed time",
			steps: func() []feedStep {
				return []feedStep{{0, sideTrunk, 1}, {0, sideConsumer, 2}}
			},
			closeAt: 200 * ms, slots: 10,
			check: func(t *testing.T, w WAV, _ RecorderStats) {
				if !isSilent(w.Trunk, 1, 10) || !isSilent(w.Consumer, 1, 10) {
					t.Error("padding not silent")
				}
			},
		},
		{
			name: "side far ahead of the clock drops frames",
			steps: func() (s []feedStep) {
				for i := range 40 { // 40 frames delivered at once
					s = append(s, feedStep{0, sideTrunk, i})
				}
				return s
			},
			closeAt: 0, slots: MaxAhead + 1,
			check: func(t *testing.T, w WAV, st RecorderStats) {
				if st.Dropped[sideTrunk] != 40-MaxAhead-1 {
					t.Errorf("dropped = %d", st.Dropped[sideTrunk])
				}
				if !slices.Equal(frameAt(w.Trunk, MaxAhead), decoded(patternFrame(MaxAhead))) {
					t.Error("last kept frame differs")
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w, st := runSchedule(t, tc.steps(), tc.closeAt)
			if len(w.Trunk) != tc.slots*rtp.FrameSamples || len(w.Consumer) != len(w.Trunk) {
				t.Fatalf("samples = %d/%d, want %d", len(w.Trunk), len(w.Consumer), tc.slots*rtp.FrameSamples)
			}
			tc.check(t, w, st)
		})
	}
}

func TestRecorderMidCallStart(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock()
	// The call has been up for a while; recording starts just before midnight UTC.
	start := time.Date(2026, 12, 8, 23, 59, 59, 990_000_000, time.UTC)
	clk.Set(start)
	s := newTestSpool(t, dir, clk)
	it := recordCall(t, s, clk, testMeta(testCallB), 25)
	if !it.StartedAt.Equal(start) || it.DurationMS != 500 {
		t.Errorf("started %v duration %d", it.StartedAt, it.DurationMS)
	}
	if want := "gossip/2026/12/08/" + testCallB + ".wav"; it.Key != want {
		t.Errorf("key = %q, want start date %q", it.Key, want)
	}
	w := parseFile(t, filepath.Join(dir, testCallB+".wav"))
	if !slices.Equal(frameAt(w.Trunk, 0), decoded(patternFrame(0))) {
		t.Error("slot 0 is not the first frame after the start")
	}
}

func TestRecorderStartErrors(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock()
	s := newTestSpool(t, dir, clk)
	bad := testMeta("../etc/passwd")
	if _, err := s.Start(bad); !errors.Is(err, ErrInvalidCallID) {
		t.Errorf("bad id: %v", err)
	}
	nob := testMeta(testCallA)
	nob.Bucket = ""
	if _, err := s.Start(nob); !errors.Is(err, ErrNoDestination) {
		t.Errorf("no bucket: %v", err)
	}
	r, err := s.Start(testMeta(testCallA))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Start(testMeta(testCallA)); !errors.Is(err, ErrAlreadyStarted) {
		t.Errorf("second start while open: %v", err)
	}
	if _, err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Close(); !errors.Is(err, ErrRecorderClosed) {
		t.Errorf("second close: %v", err)
	}
	r.Trunk(patternFrame(1)) // ignored after close, must not panic
	if _, err := s.Start(testMeta(testCallA)); !errors.Is(err, ErrAlreadyStarted) {
		t.Errorf("start while spooled: %v", err)
	}
	it := readMeta(t, dir, testCallA)
	if it.SizeBytes != HeaderSize || it.DurationMS != 0 {
		t.Errorf("empty recording = %+v", it)
	}
}

func TestRecorderConcurrentTaps(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock()
	s := newTestSpool(t, dir, clk)
	r, err := s.Start(testMeta(testCallA))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for side := range 2 {
		wg.Go(func() {
			for i := range 200 {
				if side == 0 {
					r.Trunk(patternFrame(i))
				} else {
					r.Consumer(patternFrame(i))
				}
			}
		})
	}
	wg.Go(func() {
		for range 200 {
			clk.Advance(rtp.FrameDuration / 4)
		}
	})
	wg.Wait()
	it, err := r.Close()
	if err != nil {
		t.Fatal(err)
	}
	w := parseFile(t, filepath.Join(dir, testCallA+".wav"))
	if int64(len(w.Trunk))*BlockAlign+HeaderSize != it.SizeBytes {
		t.Errorf("size mismatch: %d samples, %d bytes", len(w.Trunk), it.SizeBytes)
	}
}

func TestRecorderWriteErrorKeepsAudio(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock()
	s := newTestSpool(t, dir, clk)
	r, err := s.Start(testMeta(testCallA))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 120 { // more than the write buffer, so some audio reaches the disk
		clk.Set(testEpoch.Add(time.Duration(i) * rtp.FrameDuration))
		r.Trunk(patternFrame(i))
		r.Consumer(patternFrame(i))
	}
	r.mu.Lock()
	r.err = os.ErrClosed // simulate a failed write (disk full)
	r.mu.Unlock()
	it, err := r.Close()
	if err == nil {
		t.Fatal("Close did not report the write error")
	}
	if it.State != StateClosed || it.SizeBytes <= HeaderSize || (it.SizeBytes-HeaderSize)%BlockAlign != 0 {
		t.Fatalf("item = %+v", it)
	}
	parseFile(t, filepath.Join(dir, testCallA+".wav"))
}
