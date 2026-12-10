package recording

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/rtp"
)

// blockWith puts a non-empty directory at path, so that creating, renaming onto or
// removing path as a file fails (even for root, unlike permission bits).
func blockWith(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(path, "x"), 0o750); err != nil {
		t.Fatal(err)
	}
}

// TestSpoolFileErrors: every spool file operation reports a failing file system call
// instead of pretending it worked, and leaves no temp file behind.
func TestSpoolFileErrors(t *testing.T) {
	clk := newFakeClock()
	setup := func(t *testing.T) (*Spool, SpoolItem) {
		s := newTestSpool(t, t.TempDir(), clk)
		return s, recordCall(t, s, clk, testMeta(testCallA), 3)
	}
	t.Run("save onto a directory", func(t *testing.T) {
		s, it := setup(t)
		_ = os.Remove(s.metaPath(testCallA))
		blockWith(t, s.metaPath(testCallA))
		if err := s.save(it); err == nil {
			t.Fatal("save renamed onto a directory")
		}
		if exists(s.metaPath(testCallA) + tmpSuffix) {
			t.Error("temp file left behind")
		}
	})
	t.Run("save with the temp path taken", func(t *testing.T) {
		s, it := setup(t)
		blockWith(t, s.metaPath(testCallA)+tmpSuffix)
		if err := s.save(it); err == nil {
			t.Fatal("save wrote through a directory")
		}
	})
	t.Run("load", func(t *testing.T) {
		s, it := setup(t)
		bad := it
		bad.Version = 99
		if err := s.save(bad); err != nil {
			t.Fatal(err)
		}
		if _, err := s.load(testCallA); !errors.Is(err, errInvalidMetadata) {
			t.Errorf("unknown version: %v", err)
		}
		other := it
		other.CallID = testCallB
		if err := writeFileAtomic(s.metaPath(testCallA), mustJSON(t, other)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.load(testCallA); !errors.Is(err, errInvalidMetadata) || !strings.Contains(err.Error(), testCallB) {
			t.Errorf("metadata of another call: %v", err)
		}
		if _, err := s.load(testCallB); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("missing metadata: %v", err)
		}
	})
	for _, blocked := range []string{wavSuffix, wavSuffix + tmpSuffix, metaSuffix} {
		t.Run("remove with "+blocked+" blocked", func(t *testing.T) {
			s, _ := setup(t)
			p := filepath.Join(s.Dir(), testCallA+blocked)
			_ = os.Remove(p)
			blockWith(t, p)
			if err := s.remove(testCallA); err == nil {
				t.Error("remove ignored a failure")
			}
			if blocked != metaSuffix {
				if err := s.removeAudio(testCallA); err == nil {
					t.Error("removeAudio ignored a failure")
				}
			}
		})
	}
	t.Run("moveFailed onto a directory", func(t *testing.T) {
		s, _ := setup(t)
		blockWith(t, filepath.Join(s.Dir(), FailedDir, testCallA+wavSuffix))
		if err := s.moveFailed(testCallA); err == nil {
			t.Error("moveFailed ignored a failed rename")
		}
		if _, err := s.markFailed(SpoolItem{CallID: testCallA}, callbacks.RecordingAudioLost, nil); err == nil {
			t.Error("markFailed ignored a failed rename")
		}
	})
	t.Run("syncDir of a missing directory", func(t *testing.T) {
		if err := syncDir(filepath.Join(t.TempDir(), "gone")); err == nil {
			t.Error("no error")
		}
	})
}

func mustJSON(t *testing.T, it SpoolItem) []byte {
	t.Helper()
	s := newTestSpool(t, t.TempDir(), newFakeClock())
	if err := s.save(it); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(s.metaPath(it.CallID))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestNewSpoolOptions(t *testing.T) {
	if _, err := NewSpool(SpoolOptions{}); err == nil {
		t.Error("empty Dir accepted")
	}
	f := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewSpool(SpoolOptions{Dir: filepath.Join(f, "spool")}); err == nil {
		t.Error("spool under a regular file accepted")
	}
	dir := t.TempDir()
	s, err := NewSpool(SpoolOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if s.Dir() != dir || s.tapQueue != DefaultTapQueue || s.clock == nil || s.log == nil {
		t.Errorf("defaults: %+v", s)
	}
	if !exists(filepath.Join(dir, FailedDir)) {
		t.Error("failed/ not created")
	}
}

func TestMetaValidate(t *testing.T) {
	for name, mod := range map[string]func(*Meta){
		"call id":   func(m *Meta) { m.CallID = "call_x" },
		"bucket":    func(m *Meta) { m.Bucket = "" },
		"region":    func(m *Meta) { m.Region = "" },
		"consumer":  func(m *Meta) { m.Consumer = "Not Valid!" },
		"direction": func(m *Meta) { m.Direction = "sideways" },
	} {
		m := testMeta(testCallA)
		mod(&m)
		if err := m.validate(); err == nil {
			t.Errorf("%s: invalid meta accepted", name)
		}
	}
	if err := testMeta(testCallA).validate(); err != nil {
		t.Error(err)
	}
}

// TestFailedCallbackForAnUnqueuedRecording: the callback for a recording that never
// reached the uploader carries the stored event id, status failed and the reason.
func TestFailedCallbackForAnUnqueuedRecording(t *testing.T) {
	s := newTestSpool(t, t.TempDir(), newFakeClock())
	it := recordCall(t, s, newFakeClock(), testMeta(testCallA), 2)
	at := testEpoch.Add(time.Hour)
	cb := it.FailedCallback(callbacks.RecordingSpoolError, at)
	if cb.EventID != it.EventID || cb.Recording.Status != callbacks.RecordingFailed ||
		cb.Recording.FailureReason != callbacks.RecordingSpoolError || cb.Consumer != core.ConsumerID("agency") {
		t.Fatalf("callback %+v", cb)
	}
	if it.State != StateClosed {
		t.Error("FailedCallback changed the item")
	}
	body, err := callbacks.Encode(cb)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"failure_reason":"spool_error"`) {
		t.Errorf("body %s", body)
	}
}

func TestRealClockAndTruncate(t *testing.T) {
	c := realClock{}
	if d := time.Since(c.Now()); d < 0 || d > time.Second {
		t.Errorf("Now off by %s", d)
	}
	if err := c.Sleep(context.Background(), time.Millisecond); err != nil {
		t.Error(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Sleep(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled sleep: %v", err)
	}
	if got := truncate(strings.Repeat("x", maxLastError+10), maxLastError); len(got) != maxLastError {
		t.Errorf("truncate to %d", len(got))
	}
}

// TestS3StoreSlowAndFailingEndpoints: an S3 endpoint that never answers is cut by the
// attempt's context (no hang), and presigning without usable credentials is an error, not
// an unsigned URL.
func TestS3StoreSlowAndFailingEndpoints(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(block)
	s := newTestS3Store(t, srv.URL)
	body := []byte("RIFF....WAVE")
	sum := sha256.Sum256(body)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := s.Put(ctx, Object{Location: Location{Region: "ap-south-1", Bucket: "b", Key: "k.wav"}, ContentType: ContentType,
		Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}, bytes.NewReader(body))
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Put to a silent endpoint = %v, want the deadline", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("Put took %s past its deadline", d)
	}

	t.Setenv("AWS_CONFIG_FILE", "/nonexistent/config")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/nonexistent/credentials")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_CA_BUNDLE", "") // a CA bundle cannot be combined with a custom client
	_ = os.Unsetenv("AWS_CA_BUNDLE")
	bad, err := NewS3Store(context.Background(), S3Options{
		Endpoint: srv.URL, UsePathStyle: true, HTTPClient: srv.Client(),
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{}, errors.New("no credentials")
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	u, err := bad.Presign(context.Background(), Location{Region: "ap-south-1", Bucket: "b", Key: "k.wav"}, time.Minute)
	if err == nil || u != "" || !strings.Contains(err.Error(), "presigning b/k.wav") {
		t.Errorf("Presign without credentials = %q, %v", u, err)
	}
	if _, err := PresignRecording(context.Background(), bad, Location{Region: "ap-south-1", Bucket: "b", Key: "k.wav"}, 0); err == nil {
		t.Error("PresignRecording hid the error")
	}
}

type failingReader struct{ io.ReadSeeker }

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("read error") }

type failingSeeker struct{ io.ReadSeeker }

func (failingSeeker) Seek(int64, int) (int64, error) { return 0, errors.New("seek error") }

// TestMemStoreChecksLikeS3: the in-memory store refuses what S3 would (wrong size, wrong
// checksum), and passes on body and context errors.
func TestMemStoreChecksLikeS3(t *testing.T) {
	m := NewMemStore()
	body := []byte("audio")
	sum := sha256.Sum256(body)
	obj := Object{Location: Location{Region: "r", Bucket: "b", Key: "k"}, Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}
	ctx := context.Background()
	wrongSize := obj
	wrongSize.Size++
	if err := m.Put(ctx, wrongSize, bytes.NewReader(body)); err == nil {
		t.Error("wrong size accepted")
	}
	wrongSum := obj
	wrongSum.SHA256 = strings.Repeat("0", 64)
	if err := m.Put(ctx, wrongSum, bytes.NewReader(body)); !errors.Is(err, ErrChecksumMismatch) {
		t.Errorf("wrong checksum: %v", err)
	}
	if err := m.Put(ctx, obj, failingReader{bytes.NewReader(body)}); err == nil {
		t.Error("read error hidden")
	}
	if err := m.Put(ctx, obj, failingSeeker{bytes.NewReader(body)}); err == nil {
		t.Error("seek error hidden")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := m.Put(cctx, obj, bytes.NewReader(body)); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
	if m.Len() != 0 {
		t.Error("a refused object was stored")
	}
	if err := m.Put(ctx, obj, bytes.NewReader(body)); err != nil || m.Len() != 1 || m.Puts() != 6 {
		t.Errorf("good put: %v, %d objects, %d puts", err, m.Len(), m.Puts())
	}
}

// TestRecorderStartAudioFileUnavailable: the audio temp file cannot be created; Start
// fails, removes the metadata it wrote, and frees the call id.
func TestRecorderStartAudioFileUnavailable(t *testing.T) {
	s := newTestSpool(t, t.TempDir(), newFakeClock())
	blockWith(t, s.tmpWavPath(testCallA))
	if _, err := s.Start(testMeta(testCallA)); err == nil || !strings.Contains(err.Error(), "creating audio file") {
		t.Fatalf("Start = %v", err)
	}
	if exists(s.metaPath(testCallA)) || s.isActive(testCallA) {
		t.Error("metadata or activity left behind")
	}
}

// TestRecorderItemAndEarlyFrames: Item reports the finalised item once done, and a frame
// tapped with a time before the start lands in the first slot.
func TestRecorderItemAndEarlyFrames(t *testing.T) {
	clk := newFakeClock()
	s := newTestSpool(t, t.TempDir(), clk)
	r, err := s.Start(testMeta(testCallA))
	if err != nil {
		t.Fatal(err)
	}
	if r.Item().State != StateRecording {
		t.Errorf("Item while recording: %s", r.Item().State)
	}
	clk.Set(testEpoch.Add(-time.Second)) // a tap racing the start
	r.Trunk(patternFrame(1))
	if got := r.slotAt(testEpoch.Add(-time.Second)); got != 0 {
		t.Errorf("slot of an early frame %d", got)
	}
	clk.Set(testEpoch.Add(40 * time.Millisecond))
	it := closeAndWait(t, r)
	if r.Item().State != StateClosed || r.Item().SHA256 != it.SHA256 {
		t.Errorf("Item after finalisation %+v", r.Item())
	}
}

// TestRecordingCallbackKeepsTheDispatcherSequence: the dispatcher still holds earlier
// events of the call, so it numbers the recording callback past the stored sequence. The
// uploader saves the number actually sent, and a re-emission after a transient drop
// (queue full) reuses it: the consumer never sees one event under two sequences.
func TestRecordingCallbackKeepsTheDispatcherSequence(t *testing.T) {
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), func(o *UploaderOptions) { o.InitialBackoff = time.Second })
	it := recordCall(t, e.spool, e.clk, testMeta(testCallA), 5) // NextSequence 3
	e.sink.BeginCall(testCallA, callbacks.CallConfig{NextSequence: 7})
	e.sink.setOutcome(func(n int, _ sinkEvent) *callbacks.Result {
		if n == 1 {
			return &callbacks.Result{Reason: callbacks.DropQueueFull}
		}
		return &callbacks.Result{Delivered: true}
	})
	if err := e.up.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	first, second := e.sink.wait(t), e.sink.wait(t)
	if first.Event.Sequence != 7 || second.Event.Sequence != 7 || first.Event.EventID != second.Event.EventID {
		t.Fatalf("sequences %d then %d (event ids %s, %s), want 7 twice with one id",
			first.Event.Sequence, second.Event.Sequence, first.Event.EventID, second.Event.EventID)
	}
}

// TestFinalisationAndRepairBothFail: the recorder cannot complete its file and the
// metadata on disk is unreadable, so the uploader's repair fails too. The consumer still
// gets exactly one failed (audio_lost) recording callback with the call's event id, and
// the audio that reached the disk is kept in failed/.
func TestFinalisationAndRepairBothFail(t *testing.T) {
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), nil)
	r, err := e.spool.Start(testMeta(testCallA))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 150 {
		e.clk.Set(testEpoch.Add(time.Duration(i) * rtp.FrameDuration))
		r.Trunk(patternFrame(i))
		r.Consumer(patternFrame(i))
	}
	waitWritten(t, r, 300)
	release := stallWriter(r)
	_ = r.f.Close() // the writer's file handle fails
	// Unreadable, and not rewritable by the recorder persisting its write error.
	if err := os.Remove(e.spool.metaPath(testCallA)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(e.spool.metaPath(testCallA), 0o700); err != nil {
		t.Fatal(err)
	}
	it, err := r.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.up.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	release()
	e.run(t)
	ev := e.sink.wait(t)
	rec := ev.Event.Recording
	if rec.Status != callbacks.RecordingFailed || rec.FailureReason != callbacks.RecordingAudioLost || ev.Event.EventID != it.EventID {
		t.Fatalf("callback %+v (event %s, want %s)", rec, ev.Event.EventID, it.EventID)
	}
	select {
	case <-e.obs.gaveCh:
	case <-time.After(5 * time.Second):
		t.Fatal("observer not told")
	}
	deadline := time.Now().Add(2 * time.Second)
	for e.up.Pending() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !exists(filepath.Join(e.dir, FailedDir, testCallA+wavSuffix+tmpSuffix)) && !exists(filepath.Join(e.dir, FailedDir, testCallA+wavSuffix)) {
		t.Errorf("audio not kept in failed/: %v", listDir(t, e.dir))
	}
	if n := len(e.sink.events); n != 1 {
		t.Errorf("%d callbacks", n)
	}
}
