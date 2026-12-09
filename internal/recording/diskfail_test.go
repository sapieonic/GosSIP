package recording

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/rtp"
)

// fullDisk makes path a symlink to /dev/full: every write through it fails with ENOSPC,
// as on a full disk. The spool opens its temp files with O_CREATE|O_TRUNC, which follows
// the link. It returns the undo.
func fullDisk(t *testing.T, path string) func() {
	t.Helper()
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skip("no /dev/full")
	}
	if err := os.Symlink("/dev/full", path); err != nil {
		t.Fatal(err)
	}
	return func() { _ = os.Remove(path) }
}

// TestStartOnFullDisk: a recording that cannot write its metadata or its WAV header (disk
// full) is refused cleanly: no file is left behind, the call id is free again, and once
// space is back the same recording starts.
func TestStartOnFullDisk(t *testing.T) {
	for _, tc := range []struct {
		name, file, want string
	}{
		{"metadata", testCallA + metaSuffix + tmpSuffix, "writing metadata"},
		{"audio header", testCallA + wavSuffix + tmpSuffix, "writing header"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			clk := newFakeClock()
			s := newTestSpool(t, dir, clk)
			undo := fullDisk(t, filepath.Join(dir, tc.file))
			_, err := s.Start(testMeta(testCallA))
			if err == nil || !strings.Contains(err.Error(), tc.want) || !errors.Is(err, syscall.ENOSPC) {
				t.Fatalf("Start on a full disk = %v, want %q with ENOSPC", err, tc.want)
			}
			if s.isActive(testCallA) {
				t.Error("call id still marked active")
			}
			for _, f := range []string{testCallA + metaSuffix, testCallA + wavSuffix} {
				if exists(filepath.Join(dir, f)) {
					t.Errorf("%s left behind", f)
				}
			}
			undo()
			it := recordCall(t, s, clk, testMeta(testCallA), 5)
			if it.State != StateClosed || it.SizeBytes != HeaderSize+5*BlockAlign*rtp.FrameSamples {
				t.Errorf("recording after space came back: %+v", it)
			}
		})
	}
}

// TestUploadedButMetadataUnwritable: the object is stored but the metadata cannot be
// marked uploaded (disk full): the callback still goes out, and the audio is kept with
// the metadata still closed, so if the process dies before the callback is settled the
// next start uploads it again and re-sends the callback with the same event id.
func TestUploadedButMetadataUnwritable(t *testing.T) {
	dir := t.TempDir()
	e := newUploaderEnv(t, dir, newFakeClock(), nil)
	e.sink.setOutcome(func(int, sinkEvent) *callbacks.Result { return nil }) // the process dies with it queued
	it := recordCall(t, e.spool, e.clk, testMeta(testCallA), 5)
	if err := e.up.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	var (
		once sync.Once
		undo func()
	)
	e.store.FailWith(func(Object) error {
		// The disk fills up while the object is being stored.
		once.Do(func() { undo = fullDisk(t, filepath.Join(dir, testCallA+metaSuffix+tmpSuffix)) })
		return nil
	})
	stop := e.run(t)
	ev := e.sink.wait(t)
	if ev.Event.Recording.Status != callbacks.RecordingUploaded {
		t.Fatalf("callback %+v", ev.Event.Recording)
	}
	if !exists(filepath.Join(dir, testCallA+wavSuffix)) {
		t.Error("audio deleted though the uploaded state could not be saved")
	}
	if m := readMeta(t, dir, testCallA); m.State != StateClosed {
		t.Errorf("metadata state %s, want closed (re-upload after a restart)", m.State)
	}
	_ = stop()
	undo()

	// Restart: the item is uploaded again and its callback re-sent with the same id.
	e2 := newUploaderEnv(t, dir, newFakeClock(), nil)
	e2.run(t)
	ev2 := e2.sink.wait(t)
	if ev2.Event.EventID != ev.Event.EventID || ev2.Event.Recording.Status != callbacks.RecordingUploaded {
		t.Errorf("after restart: %+v (first event %s)", ev2.Event, ev.Event.EventID)
	}
	if e2.store.Puts() != 1 {
		t.Errorf("%d uploads after the restart, want 1", e2.store.Puts())
	}
}

// TestEnqueueOnFullDisk: a closed item whose metadata cannot be persisted is refused by
// Enqueue with the cause, and nothing is queued.
func TestEnqueueOnFullDisk(t *testing.T) {
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), nil)
	it := recordCall(t, e.spool, e.clk, testMeta(testCallA), 5)
	it.NextSequence = 9
	defer fullDisk(t, filepath.Join(e.dir, testCallA+metaSuffix+tmpSuffix))()
	if err := e.up.Enqueue(it); err == nil || !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("Enqueue on a full disk = %v", err)
	}
	if e.up.Pending() != 0 {
		t.Error("item queued although its metadata was not saved")
	}
}

// TestRecordingDiskFullMidCall fills the disk in the middle of a recording (a file size
// limit, so writes fail with EFBIG like a full disk): the audio that reached the disk is
// kept in a valid WAV, the recorder reports the error, and the uploader uploads the
// truncated recording with its callback.
func TestRecordingDiskFullMidCall(t *testing.T) {
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), nil)
	r, err := e.spool.Start(testMeta(testCallA))
	if err != nil {
		t.Fatal(err)
	}
	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
		t.Skip(err)
	}
	const limit = 96 << 10 // a bit more than one write buffer
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: limit, Max: old.Max}); err != nil {
		t.Skip(err)
	}
	restored := false
	restore := func() {
		if !restored {
			restored = true
			_ = syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old)
		}
	}
	defer restore()
	const slots = 1000 // 640 kB of audio, far past the limit
	for i := range slots {
		e.clk.Set(testEpoch.Add(time.Duration(i) * rtp.FrameDuration))
		r.Trunk(patternFrame(i))
		r.Consumer(patternFrame(i))
	}
	// The writer stops placing frames once a write failed.
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.mu.Lock()
		failed := r.err != nil
		r.mu.Unlock()
		if failed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no write error past the size limit; stats %+v", r.Stats())
		}
		time.Sleep(time.Millisecond)
	}
	e.clk.Set(testEpoch.Add(slots * rtp.FrameDuration))
	closing, err := r.Close()
	if err != nil {
		t.Fatal(err)
	}
	it, werr := r.Wait()
	restore()
	if werr == nil || !errors.Is(werr, syscall.EFBIG) {
		t.Fatalf("Wait error = %v, want EFBIG", werr)
	}
	if it.State != StateClosed || it.SizeBytes > limit || it.SizeBytes <= HeaderSize || (it.SizeBytes-HeaderSize)%BlockAlign != 0 {
		t.Fatalf("truncated item %+v", it)
	}
	w := parseFile(t, filepath.Join(e.dir, testCallA+wavSuffix))
	if got := int64(len(w.Trunk)); got*BlockAlign+HeaderSize != it.SizeBytes {
		t.Errorf("WAV holds %d samples for %d bytes", got, it.SizeBytes)
	}
	if err := e.up.Enqueue(closing); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	ev := e.sink.wait(t)
	if ev.Event.Recording.Status != callbacks.RecordingUploaded || ev.Event.Recording.SizeBytes != it.SizeBytes || !ev.Event.Recording.Truncated {
		t.Fatalf("callback %+v, want the truncated recording uploaded", ev.Event.Recording)
	}
}

// slowStore blocks every Put until its context ends (an S3 endpoint that accepts the
// connection and never answers), for the first n calls.
type slowStore struct {
	*MemStore
	n     atomic.Int32
	calls atomic.Int32
}

func (s *slowStore) Put(ctx context.Context, obj Object, body io.ReadSeeker) error {
	if s.calls.Add(1) <= s.n.Load() {
		<-ctx.Done()
		return ctx.Err()
	}
	return s.MemStore.Put(ctx, obj, body)
}

// TestUploadTimeoutIsAFailedAttempt: a Put that hangs is cut at AttemptTimeout, counted
// as a failed attempt (not a cancellation), retried with back-off, and the next attempt
// succeeds.
func TestUploadTimeoutIsAFailedAttempt(t *testing.T) {
	slow := &slowStore{MemStore: NewMemStore()}
	slow.n.Store(2)
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), func(o *UploaderOptions) {
		o.Store = slow
		o.AttemptTimeout = 30 * time.Millisecond
		o.InitialBackoff = time.Minute
	})
	it := recordCall(t, e.spool, e.clk, testMeta(testCallA), 5)
	if err := e.up.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	ev := e.sink.wait(t)
	if ev.Event.Recording.Status != callbacks.RecordingUploaded {
		t.Fatalf("callback %+v", ev.Event.Recording)
	}
	if n := slow.calls.Load(); n != 3 {
		t.Errorf("%d Put calls, want 3 (two timeouts, one success)", n)
	}
	uploaded, failed, _ := e.obs.snapshot()
	if failed != 2 || len(uploaded) != 1 || uploaded[0] != 3 {
		t.Errorf("observer: uploaded %v failed %d", uploaded, failed)
	}
	if sl := e.clk.Sleeps(); len(sl) < 2 || sl[0] != time.Minute || sl[1] != 2*time.Minute {
		t.Errorf("back-off sleeps %v, want 1m then 2m", sl)
	}
	if _, ok := slow.Get(it.Location()); !ok {
		t.Error("not stored")
	}
}

// TestGiveUpAtExactlyMaxSpoolAge pins the boundary: a failing upload is retried while the
// item is younger than MaxSpoolAge and given up by the first attempt at exactly that age.
func TestGiveUpAtExactlyMaxSpoolAge(t *testing.T) {
	for _, tc := range []struct {
		name         string
		max          time.Duration
		wantAttempts int
		wantAge      time.Duration
	}{
		// Attempts at ages 0, 1, 2, 3, 4 min (one minute back-off, no jitter).
		{"attempt at exactly the age gives up", 4 * time.Minute, 5, 4 * time.Minute},
		{"one nanosecond younger is retried", 4*time.Minute + time.Nanosecond, 6, 5 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploaderEnv(t, t.TempDir(), newFakeClock(), func(o *UploaderOptions) {
				o.MaxSpoolAge = tc.max
				o.InitialBackoff, o.MaxBackoff = time.Minute, time.Minute
			})
			e.store.FailWith(func(Object) error { return errors.New("503 slow down") })
			it := recordCall(t, e.spool, e.clk, testMeta(testCallA), 5)
			if err := e.up.Enqueue(it); err != nil {
				t.Fatal(err)
			}
			e.run(t)
			select {
			case <-e.obs.gaveCh:
			case <-time.After(5 * time.Second):
				t.Fatal("never gave up")
			}
			ev := e.sink.wait(t)
			if ev.Event.Recording.FailureReason != callbacks.RecordingUploadGaveUp {
				t.Fatalf("callback %+v", ev.Event.Recording)
			}
			if age := e.clk.Now().Sub(it.ClosedAt); age != tc.wantAge {
				t.Errorf("gave up at age %s, want %s", age, tc.wantAge)
			}
			if n := e.store.Puts(); n != tc.wantAttempts {
				t.Errorf("%d attempts, want %d", n, tc.wantAttempts)
			}
		})
	}
}

// TestDiskFullAtFinalisation: the disk fills up just as a recording is finalised, so
// neither the recorder nor the uploader's repair can write its metadata. The audio itself
// is complete, so the uploader still uploads it (one uploaded callback) instead of giving
// it up, and the spool is cleaned up once the callback is settled.
func TestDiskFullAtFinalisation(t *testing.T) {
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), nil)
	r, err := e.spool.Start(testMeta(testCallA))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 50 {
		e.clk.Set(testEpoch.Add(time.Duration(i) * rtp.FrameDuration))
		r.Trunk(patternFrame(i))
		r.Consumer(patternFrame(i))
	}
	waitWritten(t, r, 100)
	release := stallWriter(r)
	undo := fullDisk(t, filepath.Join(e.dir, testCallA+metaSuffix+tmpSuffix))
	defer undo()
	it, err := r.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.up.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	release()
	if _, err := r.Wait(); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("finalisation error %v, want ENOSPC", err)
	}
	e.run(t)
	ev := e.sink.wait(t)
	rec := ev.Event.Recording
	if rec.Status != callbacks.RecordingUploaded || rec.DurationMS != 1000 {
		t.Fatalf("callback %+v", rec)
	}
	obj, ok := e.store.Get(it.Location())
	if !ok || int64(len(obj.Body)) != rec.SizeBytes {
		t.Fatal("complete audio not stored")
	}
	deadline := time.Now().Add(2 * time.Second)
	for e.up.Pending() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	for _, f := range []string{testCallA + wavSuffix, testCallA + metaSuffix} {
		if exists(filepath.Join(e.dir, f)) {
			t.Errorf("%s left in the spool after the settled callback", f)
		}
	}
	if n := len(e.sink.events); n != 1 {
		t.Errorf("%d callbacks, want 1", n)
	}
}

// listDir returns the files under dir (relative paths), sorted.
func listDir(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			rel, _ := filepath.Rel(dir, p)
			out = append(out, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestScanEveryFileStateCombination runs the start-up scan over every combination of
// metadata state (none, recording, closed, uploaded, failed, corrupt), final audio
// (present or not) and audio temp file (present or not), and checks the invariants the
// uploader relies on: readable metadata always comes back exactly once, in a state the
// uploader can act on; audio is only ever deleted once uploaded (or when nothing could
// ever upload it: a temp file without metadata); unreadable metadata goes to failed/ with
// its audio; and a second scan changes nothing.
func TestScanEveryFileStateCombination(t *testing.T) {
	metas := []string{"none", "recording", "closed", "uploaded", "failed", "corrupt"}
	for _, meta := range metas {
		for _, wav := range []bool{false, true} {
			for _, tmp := range []bool{false, true} {
				name := meta
				if wav {
					name += "+wav"
				}
				if tmp {
					name += "+tmp"
				}
				t.Run(name, func(t *testing.T) {
					dir := t.TempDir()
					clk := newFakeClock()
					s := newTestSpool(t, dir, clk)
					it := recordCall(t, s, clk, testMeta(testCallA), 10)
					wavPath, tmpPath, metaPath := s.wavPath(testCallA), s.tmpWavPath(testCallA), s.metaPath(testCallA)
					audio, err := os.ReadFile(wavPath)
					if err != nil {
						t.Fatal(err)
					}
					switch meta {
					case "none":
						_ = os.Remove(metaPath)
					case "recording":
						m := it
						m.State, m.SHA256, m.SizeBytes, m.EndedAt, m.ClosedAt = StateRecording, "", 0, time.Time{}, time.Time{}
						if err := s.save(m); err != nil {
							t.Fatal(err)
						}
					case "uploaded":
						m := it
						m.State, m.UploadedAt = StateUploaded, clk.Now()
						if err := s.save(m); err != nil {
							t.Fatal(err)
						}
					case "failed":
						m := it
						m.State, m.FailureReason, m.FailedAt = StateFailed, callbacks.RecordingUploadGaveUp, clk.Now()
						if err := s.save(m); err != nil {
							t.Fatal(err)
						}
					case "corrupt":
						writeFile(t, metaPath, []byte(`{"version":1,"state":`))
					}
					if !wav {
						_ = os.Remove(wavPath)
					}
					if tmp {
						writeFile(t, tmpPath, audio)
					}

					items, err := newTestSpool(t, dir, clk).Scan()
					if err != nil {
						t.Fatal(err)
					}
					readable := meta != "none" && meta != "corrupt"
					if readable != (len(items) == 1) || len(items) > 1 {
						t.Fatalf("items %+v", items)
					}
					hadAudio := wav || tmp
					inSpool := exists
					inFailed := func(suffix string) bool { return exists(filepath.Join(dir, FailedDir, testCallA+suffix)) }
					if len(items) == 1 {
						got := items[0]
						switch got.State {
						case StateClosed:
							st, err := os.Stat(wavPath)
							if err != nil || st.Size() != got.SizeBytes || got.SHA256 == "" || inSpool(tmpPath) {
								t.Errorf("closed item without its exact audio: %+v (%v)", got, err)
							}
							parseFile(t, wavPath)
						case StateUploaded:
							if inSpool(wavPath) || inSpool(tmpPath) {
								t.Error("uploaded item still has audio in the spool")
							}
						case StateFailed:
							if got.FailureReason == "" || inSpool(wavPath) || inSpool(tmpPath) || readMeta(t, dir, testCallA).State != StateFailed {
								t.Errorf("failed item %+v", got)
							}
							if hadAudio && !inFailed(wavSuffix) && !inFailed(wavSuffix+tmpSuffix) {
								t.Error("a failed item's audio was deleted instead of kept in failed/")
							}
						default:
							t.Errorf("item in state %s after the scan", got.State)
						}
						if hadAudio && (meta == "recording" || meta == "closed") && got.State != StateClosed {
							t.Errorf("recoverable audio not recovered: %+v", got)
						}
					}
					if meta == "corrupt" {
						if inSpool(metaPath) || !inFailed(metaSuffix) {
							t.Error("corrupt metadata not moved to failed/")
						}
						if wav && !inFailed(wavSuffix) {
							t.Error("audio of corrupt metadata not kept in failed/")
						}
					}
					if meta == "none" && wav && !inSpool(wavPath) {
						t.Error("complete audio without metadata deleted")
					}
					// A second scan (another restart) changes nothing.
					before := listDir(t, dir)
					again, err := newTestSpool(t, dir, clk).Scan()
					if err != nil {
						t.Fatal(err)
					}
					if len(again) != len(items) || (len(items) == 1 && (again[0].State != items[0].State || again[0].SHA256 != items[0].SHA256)) {
						t.Errorf("second scan %+v, first %+v", again, items)
					}
					if after := listDir(t, dir); strings.Join(after, ",") != strings.Join(before, ",") {
						t.Errorf("second scan changed the spool: %v -> %v", before, after)
					}
				})
			}
		}
	}
}
