package recording

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestSpooledRecordingKeepsItsBucketOwner (audit COV-2): the expected bucket owner is
// fixed with the destination when the recording starts and travels in the spool item. A
// recording spooled before the consumer's bucket changed, uploaded after a restart under
// the new configuration, must still be sent with the owner of the account it was
// recorded for, whatever the current owner table says about its (old) bucket:
//   - moved: the old bucket is in no consumer's configuration any more, so the table has
//     no owner for it and the upload would go out unchecked;
//   - reassigned: another consumer now names the old bucket with its own owner, so the
//     upload would be checked against the wrong account and pass.
func TestSpooledRecordingKeepsItsBucketOwner(t *testing.T) {
	const recordedOwner = "111122223333"
	for name, owners := range map[string]map[string]string{
		"moved":      {"agency-call-recordings-v2": recordedOwner},
		"reassigned": {"agency-call-recordings-v2": recordedOwner, "agency-call-recordings": "999988887777"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			clk := newFakeClock()
			// Process 1 records under the old configuration: bucket agency-call-recordings,
			// owned by recordedOwner (the item stores it, as Spool.Start does from
			// Meta.BucketOwner). Its upload never happens: the process stops first.
			p1 := newTestSpool(t, dir, clk)
			it := recordCall(t, p1, clk, testMeta(testCallA), 20)
			setSpooledOwner(t, dir, testCallA, recordedOwner)

			// Process 2 runs the new configuration: only the new bucket table.
			fs := &fakeS3{}
			srv := httptest.NewServer(fs)
			defer srv.Close()
			store := newTestS3Store(t, srv.URL)
			store.opts.BucketOwners = owners
			e := newUploaderEnv(t, dir, clk, func(o *UploaderOptions) { o.Store = store })
			e.run(t)
			if ev := e.sink.wait(t); ev.Event == nil || ev.Event.CallID != it.CallID {
				t.Fatalf("recording callback = %+v", ev.Event)
			}
			fs.mu.Lock()
			defer fs.mu.Unlock()
			if len(fs.reqs) != 1 {
				t.Fatalf("%d PutObject requests, want 1", len(fs.reqs))
			}
			r := fs.reqs[0]
			if r.URL.Path != "/agency-call-recordings/"+it.Key {
				t.Errorf("uploaded to %s; the item's destination is fixed at start", r.URL.Path)
			}
			if got := r.Header.Get("X-Amz-Expected-Bucket-Owner"); got != recordedOwner {
				t.Errorf("x-amz-expected-bucket-owner = %q, want the owner recorded with the item %q", got, recordedOwner)
			}
		})
	}
}

// setSpooledOwner writes owner as the bucket_owner of callID's spool item on disk.
func setSpooledOwner(t *testing.T, dir, callID, owner string) {
	t.Helper()
	path := filepath.Join(dir, callID+metaSuffix)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	raw["bucket_owner"] = owner
	if b, err = json.Marshal(raw); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestSpoolStartStoresBucketOwner: Spool.Start writes the consumer's owner into the item,
// and an empty owner is stored as "" (no expectation), not left out: only items written
// before owners were stored lack the field.
func TestSpoolStartStoresBucketOwner(t *testing.T) {
	for _, owner := range []string{"111122223333", ""} {
		dir := t.TempDir()
		clk := newFakeClock()
		m := testMeta(testCallA)
		m.BucketOwner = owner
		recordCall(t, newTestSpool(t, dir, clk), clk, m, 2)
		it := readMeta(t, dir, testCallA)
		if it.BucketOwner == nil || *it.BucketOwner != owner {
			t.Errorf("owner %q: stored bucket_owner = %v", owner, it.BucketOwner)
		}
	}
}

// syncBuffer is a bytes.Buffer safe for the uploader's goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// TestSpooledRecordingWithoutOwnerUsesOwnerTable: an item spooled by a version that did
// not store the owner (no bucket_owner) is uploaded as before, with the owner the current
// configuration names for its bucket, and the start-up scan warns once for it.
func TestSpooledRecordingWithoutOwnerUsesOwnerTable(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock()
	it := recordCall(t, newTestSpool(t, dir, clk), clk, testMeta(testCallA), 20)
	path := filepath.Join(dir, testCallA+metaSuffix)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	delete(raw, "bucket_owner")
	if b, err = json.Marshal(raw); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}

	fs := &fakeS3{}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	store := newTestS3Store(t, srv.URL)
	store.opts.BucketOwners = map[string]string{"agency-call-recordings": "111122223333"}
	var logs syncBuffer
	spool, err := NewSpool(SpoolOptions{Dir: dir, Clock: clk, TapQueue: 4096,
		Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	e := newUploaderEnv(t, dir, clk, func(o *UploaderOptions) { o.Spool, o.Store = spool, store })
	e.run(t)
	if ev := e.sink.wait(t); ev.Event == nil || ev.Event.CallID != it.CallID {
		t.Fatalf("recording callback = %+v", ev.Event)
	}
	fs.mu.Lock()
	got := fs.reqs[0].Header.Get("X-Amz-Expected-Bucket-Owner")
	fs.mu.Unlock()
	if got != "111122223333" {
		t.Errorf("x-amz-expected-bucket-owner = %q, want the configured owner of the bucket", got)
	}
	if n := strings.Count(logs.String(), "no stored bucket owner"); n != 1 {
		t.Errorf("%d warnings for the item without an owner, want 1:\n%s", n, logs.String())
	}
}
